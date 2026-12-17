package tuiapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/internal/gatewayapptest/localclient"
	"github.com/caelis-labs/caelis/internal/testenv"
)

func TestProductSessionWorkbenchWorkerActivity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	workspace, store := t.TempDir(), t.TempDir()
	command := "while [ ! -f released ]; do sleep 0.05; done; printf 'worker-output'"
	if runtime.GOOS == "windows" {
		command = "while (-not (Test-Path -LiteralPath 'released')) { Start-Sleep -Milliseconds 50 }; Write-Output worker-output"
	}
	args, err := json.Marshal(map[string]any{"command": command, "yield_time_ms": 0, "sandbox_permissions": "require_escalated", "justification": "Wait for the synthetic workspace signal."})
	if err != nil {
		t.Fatal(err)
	}
	blocked, approved := make(chan struct{}), make(chan struct{})
	reused, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := testenv.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		switch step := calls.Add(1); step {
		case 1:
			close(blocked)
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
			return
		case 2:
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"RunCommand\",\"arguments\":%q}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", args)
			return
		case 3:
			select {
			case <-approved:
			case <-ctx.Done():
				return
			}
		case 4:
			close(reused)
			select {
			case <-resume:
			case <-ctx.Done():
				return
			}
		case 5:
			http.Error(w, `{"error":{"message":"synthetic failure"}}`, http.StatusBadRequest)
			return
		default:
			t.Errorf("unexpected step %d", step)
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Worker reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	openHost := func() (appserver.AppServerClients, func()) {
		t.Helper()
		clients, stop, err := localclient.New(ctx, store, workspace, provider.URL, provider.Client())
		if err != nil {
			t.Fatal(err)
		}
		closeHost := sync.OnceFunc(func() {
			if err := stop(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(closeHost)
		return clients, closeHost
	}
	clients, stop := openHost()
	release := sync.OnceFunc(func() {
		if err := os.WriteFile(filepath.Join(workspace, "released"), nil, 0600); err != nil {
			t.Error(err)
		}
	})
	defer release()
	create := func(title, cwd string) string {
		t.Helper()
		created, err := clients.Sessions.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-" + title}, CWD: cwd, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		if title == "Worker" {
			_, err = clients.Configuration.ConfigureSessionMode(ctx, appserver.SessionModeRequest{WriteBase: appserver.WriteBase{SessionID: created.SessionID, OperationID: "manual", ExpectedRevision: &created.Revision}, Mode: "manual"})
			if err != nil {
				t.Fatal(err)
			}
		}
		return created.SessionID
	}
	starter, err := appserver.NewSessionTurnClient(clients.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	start := func(id string) appserver.SessionTurn {
		t.Helper()
		turn, err := starter.Start(ctx, appserver.SessionTurnStartRequest{SessionID: id, Input: "Synthetic work"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = turn.Close() })
		return turn
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	background := start(create("Control", t.TempDir()))
	wait(blocked)
	worker := create("Worker", workspace)
	first := start(worker)
	picker := func() *Model {
		wb := clients.Sessions.(appserver.SessionWorkbenchClient)
		m := NewModel(Config{Context: ctx, NoAnimation: true, NoColor: true, SessionWorkbench: wb.ListSessionWorkbench})
		m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
		openSessionPickerForTest(t, m)
		return m
	}
	m := picker()
	check := func(phase, workerStatus, controlStatus string) {
		t.Helper()
		frame := ansi.Strip(m.View().Content)
		for title, want := range map[string]string{"Worker": workerStatus, "Control": controlStatus} {
			found := false
			for line := range strings.SplitSeq(frame, "\n") {
				_, text, _ := strings.Cut(line, "│")
				if strings.Contains(text, title) {
					t.Logf("%s: %s", phase, strings.TrimSpace(text))
					found = strings.Contains(text, want)
					break
				}
			}
			if !found {
				t.Errorf("%s: expected %s %s:\n%s", phase, title, want, frame)
			}
		}
	}
	refresh := func() tea.Cmd {
		t.Helper()
		s := m.sessionPicker
		_, load := m.Update(sessionPickerRefreshMsg{request: s.request, refresh: s.refresh})
		_, tick := m.Update(load())
		return tick
	}
	// Observe an actual approval while the independent control Turn is blocked.
	for event := range first.Events() {
		if event.Kind != eventstream.KindRequestPermission {
			continue
		}
		state, err := clients.Sessions.InspectSession(ctx, appserver.StateRequest{SessionID: worker})
		if err != nil || state.Approval.Active == nil || !state.Run.WaitingApproval {
			t.Fatalf("waiting: %+v, %v", state, err)
		}
		refresh()
		check("approval", "Active", "Active")
		option := ""
		for _, choice := range state.Approval.Active.Permission.Options {
			if choice.Kind == "allow_once" {
				option = choice.ID
			}
		}
		if option == "" {
			t.Fatal("missing allow_once option")
		}
		if err := first.ResolveApproval(ctx, appserver.ApprovalResolution{RequestID: event.ApprovalRequestID, Outcome: "selected", Approved: true, OptionID: option}); err != nil {
			t.Fatal(err)
		}
		close(approved)
		break
	}
	terminal := func(turn appserver.SessionTurn, want string) uint64 {
		t.Helper()
		for event := range turn.Events() {
			if !eventstream.IsTurnTerminalLifecycle(event) {
				continue
			}
			seq := eventstream.TerminalSessionResultSequence(event)
			t.Logf("terminal %s %s %s resultSeq=%d", turn.SessionID(), event.TurnID, event.Lifecycle.State, seq)
			if event.TurnID != turn.Target().TurnID || event.Lifecycle.State != want || want == "completed" && seq == 0 {
				t.Fatalf("terminal = %+v, want %s", event, want)
			}
			waitWorkbenchTurnIdle(t, ctx, clients.Sessions, turn.SessionID())
			return seq
		}
		t.Fatalf("missing terminal: %v, %v", turn.Err(), ctx.Err())
		return 0
	}
	firstSeq := terminal(first, "completed")
	tasks, err := clients.Tasks.List(ctx, taskstream.ListRequest{SessionID: worker})
	if err != nil || len(tasks.Tasks) != 1 || !tasks.Tasks[0].Running {
		t.Fatalf("yielded command = %+v, %v", tasks, err)
	}
	term := appserver.TerminalRequest{SessionID: worker, TerminalID: tasks.Tasks[0].TaskID}
	tick := refresh()
	check("yielded command", "Active", "Active")
	release()
	exit, err := clients.Terminal.WaitTerminal(ctx, term)
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 0 {
		t.Fatalf("command exit = %+v, %v", exit, err)
	}
	// Execute the refresh scheduled by the still-open picker. No further
	// prompt, Task read or Session switch can clear the stale flag for it.
	_, load := m.Update(tick())
	m.Update(load())
	check("exited command", "Ready", "Active")
	m.closeSessionPicker()
	openSessionPickerForTest(t, m)
	check("reopen", "Ready", "Active")
	m = picker()
	check("fresh TUI", "Ready", "Active")
	tasks, err = clients.Tasks.List(ctx, taskstream.ListRequest{SessionID: worker})
	if err != nil || len(tasks.Tasks) != 1 || tasks.Tasks[0].TaskID != term.TerminalID || !tasks.Tasks[0].Running {
		t.Fatalf("listing consumed command: %+v, %v", tasks, err)
	}
	t.Logf("exit=%d Task=%s retained running=%t", *exit.ExitCode, term.TerminalID, tasks.Tasks[0].Running)
	next := start(worker)
	wait(reused)
	refresh()
	check("reused", "Active", "Active")
	close(resume)
	nextSeq := terminal(next, "completed")
	refresh()
	check("reused completion", "Ready", "Active")
	if err := background.Cancel(ctx, "stop control"); err != nil {
		t.Fatal(err)
	}
	terminal(background, "cancelled")
	refresh()
	check("cancelled", "Ready", "Inactive")
	failed := start(background.SessionID())
	terminal(failed, "failed")
	refresh()
	check("failed", "Ready", "Failed")
	stop()
	clients, _ = openHost()
	m = picker()
	check("restarted Host", "Ready", "Failed")

	// Verify that both displayed results survived an actual Store reopen.
	replay, err := clients.Sessions.Reconnect(ctx, appserver.ReconnectRequest{SessionID: worker, HistoryTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Subscription.Close()
	var results []uint64
	for delivery := range replay.Subscription.Deliveries() {
		for _, event := range delivery.Events {
			if seq := eventstream.SessionResultSequence(event); seq > 0 {
				results = append(results, seq)
			}
		}
		if delivery.Kind == appserver.FeedDeliverySync {
			break
		}
	}
	t.Logf("replayed result positions %v", results)
	if len(results) != 2 || results[0] != firstSeq || results[1] != nextSeq || calls.Load() != 5 {
		t.Fatalf("replayed results %v, want [%d %d], model calls %d", results, firstSeq, nextSeq, calls.Load())
	}
	wb := clients.Sessions.(appserver.SessionWorkbenchClient)
	if err := wb.AcknowledgeSessionRead(ctx, worker, appserver.SessionReadReceipt{ThroughSeq: nextSeq}); err != nil {
		t.Fatal(err)
	}
	refresh()
	check("waiting for next prompt", "Inactive", "Failed")
}

// The terminal event can arrive before the Host releases its Turn claim.
func waitWorkbenchTurnIdle(t *testing.T, ctx context.Context, sessions appserver.SessionClient, id string) {
	t.Helper()
	for {
		state, err := sessions.InspectSession(ctx, appserver.StateRequest{SessionID: id, RequireIdle: true})
		if !errors.Is(err, session.ErrFenceConflict) {
			if err != nil || state.Run.Active || state.Approval.Active != nil || state.Approval.QueuedCount != 0 {
				t.Fatalf("expected idle %s: run=%+v approval=%+v err=%v", id, state.Run, state.Approval, err)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
