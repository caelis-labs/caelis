package gatewayapp_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/taskstream"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/appserveradapter"
)

type sharedWorkerProvider struct {
	nativeModelScript
	mu      sync.Mutex
	count   int
	blockAt int
	blocked chan context.Context
	release chan struct{}
	done    <-chan struct{}
}

func (p *sharedWorkerProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.count++
	n := p.count
	p.mu.Unlock()
	blockAt := p.blockAt
	if blockAt == 0 {
		blockAt = 2
	}
	// Record the actual wire request even if its response is discarded. Keep
	// the cancelled transport on the stack until detach and replay have raced it.
	response, err := p.nativeModelScript.RoundTrip(req)
	if err == nil && n == blockAt {
		p.blocked <- req.Context()
		select {
		case <-p.release:
		case <-p.done:
		}
		if err := req.Context().Err(); err != nil {
			_ = response.Body.Close()
			return nil, err
		}
	}
	return response, err
}

func TestApplicationMainHTTPSteeringContinuesCurrentTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	p := &sharedWorkerProvider{blockAt: 1, blocked: make(chan context.Context, 1), release: make(chan struct{}), done: ctx.Done()}
	h := startApplicationHTTPHost(t, filepath.Join(root, "store"), root, p)
	defer h.close(t)
	defer cancel()
	status, err := h.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.host.ConnectModel(ctx, appserver.ConnectModelRequest{WriteBase: appserver.WriteBase{OperationID: "model", ExpectedRevision: &status.Configuration.Revision}, Config: appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC"}}); err != nil {
		t.Fatal(err)
	}
	bot, _ := connectSessionOwnerHTTP(t, ctx, h, "owner", filepath.Join(root, "bot.token"))
	sid := createApplicationHTTPSession(t, ctx, bot, "main")
	feed, err := bot.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	started, err := bot.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "main-start", SessionID: sid}, Input: "MAIN_INPUT_SENTINEL", DisplayInput: "original question", SourceKind: "user"})
	if err != nil {
		t.Fatal(err)
	}
	var generating context.Context
	select {
	case generating = <-p.blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	steer := appserver.SteerRequest{WriteBase: appserver.WriteBase{OperationID: "main-steer", SessionID: sid}, Target: started.Target, Input: "MAIN_STEERING_SENTINEL"}
	for range 2 {
		if receipt, err := bot.Steer(ctx, steer); err != nil || receipt.InputStatus != "accepted" {
			t.Fatalf("main steering: %+v %v", receipt, err)
		}
	}
	select {
	case <-generating.Done():
	case <-ctx.Done():
		t.Fatal("steering did not interrupt transport")
	}
	close(p.release)
	var live []eventstream.Envelope
	applied := 0
	for done := false; !done; {
		select {
		case delivery, ok := <-feed.Subscription.Deliveries():
			if !ok {
				t.Fatal("main subscription closed")
			}
			live = append(live, delivery.Events...)
			for _, e := range delivery.Events {
				if e.InputOperationID == steer.OperationID && e.InputStatus == "applied" {
					applied++
				}
				if eventstream.IsTurnTerminalLifecycle(e) && e.TurnID == started.Target.TurnID {
					if e.Lifecycle.State != "completed" {
						t.Fatalf("main terminal: %+v", e)
					}
					done = true
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var ids [2]string
	for view, events := range [][]eventstream.Envelope{live, applicationHTTPHistory(t, ctx, bot, sid)} {
		n := 0
		for _, e := range events {
			if eventstream.UpdateType(e.Update) != eventstream.UpdateUserMessage {
				continue
			}
			if n >= len(ids) || e.InputOperationID != []string{"main-start", steer.OperationID}[n] || e.InputStatus != "applied" || e.EventID == "" || e.TurnID != started.Target.TurnID {
				t.Fatalf("view %d, input %d correlation: %+v", view, n, e)
			}
			if view == 0 {
				ids[n] = e.EventID
			} else if e.EventID != ids[n] {
				t.Fatal("replay changed user identity")
			}
			if n == 0 && e.Update.(eventstream.ContentChunk).Content.(eventstream.TextContent).Text != "original question" {
				t.Fatal("execution input leaked into display")
			}
			n++
		}
		if n != len(ids) {
			t.Fatalf("view %d has %d inputs", view, n)
		}
	}
	p.nativeModelScript.mu.Lock()
	defer p.nativeModelScript.mu.Unlock()
	if applied != 1 || len(p.seen) != 2 || strings.Count(string(p.seen[1]), "MAIN_STEERING_SENTINEL") != 1 || strings.Count(string(p.seen[1]), "MAIN_INPUT_SENTINEL") != 1 {
		t.Fatalf("main continuation: applied=%d model steps=%d", applied, len(p.seen))
	}
}

func TestSharedWorkerHTTPAttachSteerDetachAndReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "input.txt"), []byte("COMPLETED_TOOL_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &sharedWorkerProvider{blocked: make(chan context.Context, 1), release: make(chan struct{}), done: ctx.Done()}
	p.set(nativeModelTool{"Read", `{"path":"input.txt"}`})
	h := startApplicationHTTPHost(t, filepath.Join(root, "store"), workspace, p)
	defer h.close(t)
	defer cancel()
	status, err := h.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.host.ConnectModel(ctx, appserver.ConnectModelRequest{WriteBase: appserver.WriteBase{OperationID: "model", ExpectedRevision: &status.Configuration.Revision}, Config: appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"}})
	if err != nil {
		t.Fatal(err)
	}
	bot, _ := connectSessionOwnerHTTP(t, ctx, h, "owner", filepath.Join(root, "bot.token"))
	other, _ := connectSessionOwnerHTTP(t, ctx, h, "foreign-owner", filepath.Join(root, "other.token"))
	req := appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-worker"}, CWD: workspace, Title: "Shared work", Model: "custom/gpt-4.1"}
	created, err := bot.CreateSession(ctx, req)
	if err != nil || created.SessionID == "" || created.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create: %+v %v", created, err)
	}
	sid := created.SessionID
	duplicate, err := bot.CreateSession(ctx, req)
	if err != nil || duplicate.SessionID != sid {
		t.Fatalf("duplicate create: %+v %v", duplicate, err)
	}
	if _, err := other.InspectSession(ctx, appserver.StateRequest{SessionID: sid}); err == nil {
		t.Fatal("another application acquired worker")
	}
	if _, err := h.host.InspectSession(ctx, appserver.StateRequest{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	botClients, err := httpclient.AppServerClients(bot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := botClients.Tasks.List(ctx, taskstream.ListRequest{SessionID: sid}); err != nil {
		t.Fatalf("owned task directory: %v", err)
	}
	otherClients, err := httpclient.AppServerClients(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherClients.Tasks.List(ctx, taskstream.ListRequest{SessionID: sid}); err == nil {
		t.Fatal("another application acquired task directory")
	}
	feed, err := bot.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	clients, err := httpclient.AppServerClients(h.host)
	if err != nil {
		t.Fatal(err)
	}
	tui, err := appserveradapter.NewAppServerAdapter(appserveradapter.AppServerAdapterConfig{Surface: "cli-tui", WorkspaceDir: workspace, Sessions: clients.Sessions, Participants: clients.Participants, Status: clients.Status, Configuration: clients.Configuration, Agents: clients.Agents, Completion: clients.Completion, Plugins: clients.Plugins})
	if err != nil {
		t.Fatal(err)
	}
	defer tui.Close()
	view, err := tui.ResumeSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	started, err := bot.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "start", SessionID: sid}, Input: "Read input.txt once, then finish."})
	if err != nil {
		t.Fatal(err)
	}
	var generating context.Context
	select {
	case generating = <-p.blocked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	steer := appserver.SteerRequest{WriteBase: appserver.WriteBase{OperationID: "bot-steer", SessionID: sid}, Target: started.Target, Input: "BOT_STEERING_SENTINEL"}
	receipt, err := bot.Steer(ctx, steer)
	if err != nil || receipt.InputStatus != "accepted" {
		t.Fatalf("steer: %+v %v", receipt, err)
	}
	repeated, err := bot.Steer(ctx, steer)
	if err != nil || repeated.InputStatus != "accepted" {
		t.Fatalf("repeat: %+v %v", repeated, err)
	}
	steer.Input = "conflicting payload"
	if _, err := bot.Steer(ctx, steer); err == nil {
		t.Fatal("same operation accepted different input")
	}
	// Refresh the selected TUI snapshot to the exact running Turn, then submit
	// through the same adapter used by the terminal, without a second prompt.
	if _, err := tui.ResumeSession(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := tui.Submit(ctx, controlprompt.Submission{Text: "USER_STEERING_SENTINEL", Mode: controlprompt.SubmissionModeActiveTurn}); err != nil {
		t.Fatal(err)
	}
	_ = view.Reconnect.Close()
	if err := tui.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := bot.InspectSession(ctx, appserver.StateRequest{SessionID: sid})
	if err != nil || !state.Run.Active {
		t.Fatalf("detach stopped Worker: %+v %v", state.Run, err)
	}
	select {
	case <-generating.Done():
	case <-ctx.Done():
		t.Fatal("steering did not interrupt transport")
	}
	close(p.release)
	var cursor string
	var applied int
	for done := false; !done; {
		select {
		case delivery, ok := <-feed.Subscription.Deliveries():
			if !ok {
				t.Fatalf("Bot subscription closed: %v", feed.Subscription.Err())
			}
			for _, e := range delivery.Events {
				if e.InputOperationID == "bot-steer" && e.InputStatus == "applied" {
					applied++
				}
				if eventstream.IsTurnTerminalLifecycle(e) && e.TurnID == started.Target.TurnID {
					if e.Lifecycle.State != "completed" {
						t.Fatalf("worker terminal: %+v", e)
					}
					done = true
				}
			}
			if delivery.NextCursor != "" {
				cursor = delivery.NextCursor
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if applied != 1 {
		t.Fatalf("applied receipts=%d", applied)
	}
	steer.OperationID, steer.Input = "late-steer", "must not start another Turn"
	if _, err := bot.Steer(ctx, steer); err == nil {
		t.Fatal("completed Turn accepted stale steering")
	}
	history := applicationHTTPHistory(t, ctx, bot, sid)
	inputs, toolCalls := 0, 0
	for _, e := range history {
		if e.InputOperationID == "bot-steer" {
			inputs++
		}
		if eventstream.UpdateType(e.Update) == eventstream.UpdateToolCall {
			toolCalls++
		}
	}
	if inputs != 1 || toolCalls != 1 {
		t.Fatalf("replay inputs=%d tool calls=%d", inputs, toolCalls)
	}
	p.nativeModelScript.mu.Lock()
	seen := append([][]byte(nil), p.seen...)
	p.nativeModelScript.mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("model requests=%d, want three", len(seen))
	}
	continued := string(seen[2])
	if !strings.Contains(continued, "COMPLETED_TOOL_SENTINEL") ||
		strings.Count(continued, "BOT_STEERING_SENTINEL") != 1 ||
		strings.Count(continued, "USER_STEERING_SENTINEL") != 1 ||
		strings.Index(continued, "BOT_STEERING_SENTINEL") > strings.Index(continued, "USER_STEERING_SENTINEL") {
		t.Fatal("safe-point context lost completed work or ordered inputs")
	}
	_ = feed.Subscription.Close()
	missed, err := h.host.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "user-while-disconnected", SessionID: sid}, Input: "A user Turn while Bot is disconnected"})
	if err != nil {
		t.Fatal(err)
	}
	waitApplicationHTTPIdle(t, ctx, h.host, sid)
	resumed, err := bot.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid, Cursor: cursor})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Subscription.Close()
	for caughtUp := false; !caughtUp; {
		select {
		case d, ok := <-resumed.Subscription.Deliveries():
			if !ok {
				t.Fatal("reconnect closed before recovering missed Turn")
			}
			for _, e := range d.Events {
				if eventstream.IsTurnTerminalLifecycle(e) && e.TurnID == missed.Target.TurnID {
					caughtUp = true
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// A later user Turn is delivered on the Bot's same Session subscription.
	next, err := h.host.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "user-next", SessionID: sid}, Input: "A user initiated new Turn"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case d, ok := <-resumed.Subscription.Deliveries():
			if !ok {
				t.Fatal(io.EOF)
			}
			for _, e := range d.Events {
				if eventstream.IsTurnTerminalLifecycle(e) && e.TurnID == next.Target.TurnID {
					return
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestSharedWorkerHTTPApprovalCompetition(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	root := t.TempDir()
	p := &nativeModelScript{}
	p.set(nativeModelTool{"RunCommand", `{"command":"echo approval-fixture","sandbox_permissions":"require_escalated","justification":"Synthetic approval race"}`})
	h := startApplicationHTTPHost(t, filepath.Join(root, "store"), root, p)
	defer h.close(t)
	defer cancel()
	status, err := h.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.host.ConnectModel(ctx, appserver.ConnectModelRequest{WriteBase: appserver.WriteBase{OperationID: "model", ExpectedRevision: &status.Configuration.Revision}, Config: appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC"}}); err != nil {
		t.Fatal(err)
	}
	bot, _ := connectSessionOwnerHTTP(t, ctx, h, "owner", filepath.Join(root, "bot.token"))
	created, err := bot.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create"}, CWD: root})
	if err != nil {
		t.Fatal(err)
	}
	sid := created.SessionID
	if _, err = h.host.ConfigureSessionMode(ctx, appserver.SessionModeRequest{WriteBase: appserver.WriteBase{OperationID: "manual", SessionID: sid, ExpectedRevision: &created.Revision}, Mode: "manual"}); err != nil {
		t.Fatal(err)
	}
	feed, err := bot.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	if _, err = bot.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "start", SessionID: sid}, Input: "Request the synthetic command, respecting the approval decision."}); err != nil {
		t.Fatal(err)
	}
	var approval *appserver.ActiveApproval
	for approval == nil {
		select {
		case d, ok := <-feed.Subscription.Deliveries():
			if !ok {
				t.Fatal(feed.Subscription.Err())
			}
			for _, e := range d.Events {
				if e.Kind == eventstream.KindRequestPermission {
					state, e := bot.InspectSession(ctx, appserver.StateRequest{SessionID: sid})
					if e != nil {
						t.Fatal(e)
					}
					approval = state.Approval.Active
				}
				if eventstream.IsTurnTerminalLifecycle(e) {
					t.Fatalf("completed without approval: %+v", e)
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	option := ""
	for _, o := range approval.Permission.Options {
		if strings.HasPrefix(o.Kind, "reject") {
			option = o.ID
			break
		}
	}
	if option == "" {
		t.Fatalf("no reject choice: %+v", approval.Permission)
	}
	request := appserver.ResolveApprovalRequest{WriteBase: appserver.WriteBase{OperationID: "bot-decision", SessionID: sid}, Target: approval.Target, ApprovalRequestID: string(approval.RequestID), Outcome: "selected", OptionID: option}
	results := make(chan appserver.CommandResult, 2)
	start := make(chan struct{})
	for i, client := range []*httpclient.Client{bot, h.host} {
		go func(i int, c *httpclient.Client) {
			<-start
			r := request
			if i == 1 {
				r.OperationID = "user-decision"
			}
			v, _ := c.ResolveApproval(ctx, r)
			results <- v
		}(i, client)
	}
	close(start)
	successes := 0
	for range 2 {
		select {
		case r := <-results:
			if r.Outcome == appserver.OutcomeCommitted {
				successes++
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if successes != 1 {
		t.Fatalf("approval winners=%d", successes)
	}
	request.OperationID = "stale-decision"
	if r, e := bot.ResolveApproval(ctx, request); e == nil && r.Outcome == appserver.OutcomeCommitted {
		t.Fatal("stale approval applied")
	}
}
