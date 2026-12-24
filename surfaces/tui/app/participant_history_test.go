package tuiapp

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/uipreferences"
)

func TestParticipantHistoryCompletedSnapshotTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sub := newTUIProtocolTaskSubscription()
		service := &subagentRosterTestTaskStreamService{subscription: sub}
		service.list.Tasks = []taskstream.TaskDescriptor{{
			SessionID: "session", TaskID: "task", Kind: task.KindSubagent, Handle: "palo",
			State: task.StateCompleted, ParentTool: taskstream.ParentTool{ToolCallID: "spawn"},
		}}
		messages := make(chan tea.Msg, 16)
		sender := &ProgramSender{Send: func(msg tea.Msg) { messages <- msg }}
		defer sender.Close()
		m := NewModel(Config{NoColor: true, NoAnimation: true, TaskStreams: bindTaskStreamTestClient(t, service), ProgramSender: sender})
		m.currentSessionID = "session"
		m.Update(tea.WindowSizeMsg{Width: 160, Height: 32})
		applySubagentDirectorySnapshotForTest(m, 1, service.list.Tasks)
		if !m.openSubagentOutputOverlay("", "spawn") {
			t.Fatal("open participant")
		}
		defer m.closeSubagentOutputOverlay()
		m.Update(receiveTUITaskStreamMessage[taskStreamResolvedMsg](t, messages))
		m.Update(receiveTUITaskStreamMessage[taskStreamOpenedMsg](t, messages))
		sub.deliveries <- taskstream.Delivery{Kind: taskstream.DeliveryReplaceBegin, Source: taskstream.SourceReplacement, SnapshotID: "history"}
		m.Update(receiveTUITaskStreamMessage[taskStreamBatchMsg](t, messages))
		m.setSubagentLayout(uipreferences.Right)
		if frame := m.View().Content; !m.workspaceLayout().split || !strings.Contains(frame, "Loading participant history") {
			t.Fatalf("initial history:\n%s", frame)
		}
		time.Sleep(taskStreamRecoveryBudget)
		closed := receiveTUITaskStreamMessage[taskStreamClosedMsg](t, messages)
		if !errorcode.Is(closed.err, errorcode.Timeout) {
			t.Fatalf("timeout = %v", closed.err)
		}
		m.Update(closed)
		if frame := m.View().Content; !strings.Contains(frame, "Participant history is unavailable") {
			t.Fatalf("timeout left cached loading frame:\n%s", frame)
		}
		applySubagentDirectorySnapshotForTest(m, 2, service.list.Tasks)
		frame := ansi.Strip(m.View().Content)
		t.Logf("completed participant after timeout:\n%s", frame)
		if m.taskStreamWanted["task"] || m.subagentOutputViews["spawn"].history != nil || m.subagentOutputPulseActive() ||
			!strings.Contains(frame, "Participant history is unavailable") || strings.Contains(frame, "Loading participant") || strings.Contains(frame, "Reconnecting") {
			t.Fatalf("completed history still waiting:\n%s", frame)
		}
	})
}

func newParticipantHistoryPane(t *testing.T, state task.State) (*Model, *subagentOutputView) {
	t.Helper()
	m := NewModel(Config{NoColor: true, NoAnimation: true})
	m.width, m.height = 120, 28
	m.currentSessionID = "session"
	view := m.ensureSubagentOutputView("spawn")
	view.taskHandle = "palo"
	m.subagentRosterTasks["spawn"] = taskstream.TaskDescriptor{TaskID: "task", State: state, Running: state == task.StateRunning}
	if !m.openSubagentOutputOverlay("", "spawn") {
		t.Fatal("open participant")
	}
	m.taskStreamWanted["task"] = true
	m.taskStreamTokens["task"] = 7
	m.taskStreamHandlesByID["task"] = "palo"
	m.taskStreamIDsByCallID["spawn"] = "task"
	m.taskStreamCallIDsByID["task"] = "spawn"
	return m, view
}

func TestParticipantHistoryIdleFollowEndsAfterCommit(t *testing.T) {
	for _, text := range []string{"", "restored reply"} {
		t.Run("reply="+text, func(t *testing.T) {
			m, v := newParticipantHistoryPane(t, task.StateCompleted)
			batch := taskStreamBatchMsg{sessionID: "session", taskID: "task", token: 7, phase: taskstream.DeliveryStatus, activityID: "turn"}
			m.Update(batch)
			if v.historyResolved || !m.taskStreamFollowing["task"].IsZero() {
				t.Fatal("status committed history")
			}
			batch.phase = taskstream.DeliveryReplaceBegin
			m.Update(batch)
			want := "No participant history."
			if text != "" {
				want = text
				batch.phase = taskstream.DeliveryReplacePage
				batch.events = []eventstream.Envelope{participantHistoryReply(text)}
				m.Update(batch)
			}
			batch.phase, batch.events, batch.cursor = taskstream.DeliveryReplaceEnd, nil, "committed"
			m.Update(batch)
			if !m.taskStreamWanted["task"] || !v.historyResolved {
				t.Fatal("snapshot detached healthy follower")
			}
			_, cmd := m.handleTaskStreamClosed(taskStreamClosedMsg{sessionID: "session", taskID: "task", token: 7})
			frame := ansi.Strip(m.renderSubagentOutputOverlay())
			if cmd != nil || m.taskStreamWanted["task"] || m.taskStreamCursors["task"] != "committed" ||
				!strings.Contains(frame, want) || strings.Contains(frame, "Reconnecting") || strings.Contains(frame, "Loading") {
				t.Fatalf("idle end:\n%s", frame)
			}
		})
	}
}

func participantHistoryReply(text string) eventstream.Envelope {
	return eventstream.Envelope{
		Kind: eventstream.KindSessionUpdate, SessionID: "session", TurnID: "turn", Scope: eventstream.ScopeSubagent, ScopeID: "task",
		ParentTool: &eventstream.ParentToolRelation{ToolCallID: "spawn", ToolName: "StartThread"},
		Update:     eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, MessageID: "reply", Content: eventstream.TextContent{Type: "text", Text: text}},
	}
}

func TestParticipantHistoryFailureRetainsCommittedOutput(t *testing.T) {
	for _, code := range []errorcode.Code{errorcode.PermissionDenied, errorcode.Unavailable} {
		t.Run(string(code), func(t *testing.T) {
			m, v := newParticipantHistoryPane(t, task.StateFailed)
			v.block.AppendStreamEvent(SEAssistant, "previous reply", narrativeSourceIdentity{})
			v.historyResolved = true
			m.taskStreamCursors["task"] = "previous"
			old := v.document
			batch := taskStreamBatchMsg{sessionID: "session", taskID: "task", token: 7, phase: taskstream.DeliveryReplaceBegin}
			m.Update(batch)
			batch.phase, batch.events = taskstream.DeliveryReplacePage, []eventstream.Envelope{participantHistoryReply("unfinished")}
			m.Update(batch)
			if code == errorcode.Unavailable {
				m.taskStreamRecovery["spawn"] = time.Now().Add(-time.Second)
			}
			m.Update(taskStreamClosedMsg{sessionID: "session", taskID: "task", token: 7, err: errorcode.New(code, "cannot observe")})
			frame := ansi.Strip(m.renderSubagentOutputOverlay())
			if v.document != old || v.history != nil || m.taskStreamCursors["task"] != "previous" || m.taskStreamWanted["task"] || m.subagentOutputCurrentStatus(v) != subagentOutputFailed ||
				!strings.Contains(frame, "previous reply") || strings.Contains(frame, "unfinished") || !strings.Contains(frame, "Live output unavailable") || strings.Contains(frame, "Reconnecting") {
				t.Fatalf("failed replacement:\n%s", frame)
			}
		})
	}
}

func TestParticipantHistoryResolutionStopsAndSwitchIgnoresOldRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &subagentRosterTestTaskStreamService{}
		messages := make(chan tea.Msg, 16)
		sender := &ProgramSender{Send: func(msg tea.Msg) { messages <- msg }}
		defer sender.Close()
		m := NewModel(Config{NoColor: true, NoAnimation: true, TaskStreams: bindTaskStreamTestClient(t, service), ProgramSender: sender})
		m.currentSessionID = "session"
		m.width, m.height = 120, 28
		for _, name := range []string{"palo", "other"} {
			addSubagentRosterTestView(m, name, name, name, "completed", time.Unix(1, 0), time.Unix(2, 0))
		}
		defer m.closeSubagentOutputOverlay()
		open := func(name string) taskStreamResolvedMsg {
			t.Helper()
			if !m.openSubagentOutputOverlay("", name) {
				t.Fatal("cannot open", name)
			}
			return receiveTUITaskStreamMessage[taskStreamResolvedMsg](t, messages)
		}
		first := open("palo")
		_, cmd := m.handleTaskStreamResolved(first)
		if cmd == nil {
			t.Fatal("discovery miss did not retry")
		}
		retry := cmd().(taskStreamResolveRetryMsg)
		other := open("other")
		m.Update(retry)
		m.Update(first)
		other.err = errorcode.New(errorcode.PermissionDenied, "denied")
		m.Update(other)
		if frame := ansi.Strip(m.renderSubagentOutputOverlay()); !strings.Contains(frame, "Participant history is unavailable") || strings.Contains(frame, "Reconnecting") {
			t.Fatalf("rejected:\n%s", frame)
		}
		msg := open("palo")
		m.Update(retry)
		for range taskStreamCleanExitRetries {
			_, cmd = m.handleTaskStreamResolved(msg)
			if cmd == nil {
				t.Fatal("directory retry stopped early")
			}
			m.Update(cmd())
			msg = receiveTUITaskStreamMessage[taskStreamResolvedMsg](t, messages)
		}
		_, cmd = m.handleTaskStreamResolved(msg)
		m.reconcileSubagentOutputTaskStreams()
		synctest.Wait()
		if cmd != nil || m.taskStreamResolveTokens["palo"] != 0 || len(messages) != 0 || !strings.Contains(m.renderSubagentOutputOverlay(), "Participant history is unavailable") {
			t.Fatal("terminal resolution continued after exhaustion")
		}
	})
}

func TestParticipantHistoryEmptySnapshotKeepsExistingOutput(t *testing.T) {
	m, v := newParticipantHistoryPane(t, task.StateCompleted)
	v.block.AppendStreamEvent(SEAssistant, "previous reply", narrativeSourceIdentity{})
	batch := taskStreamBatchMsg{sessionID: "session", taskID: "task", token: 7, phase: taskstream.DeliveryReplaceBegin}
	m.Update(batch)
	batch.phase, batch.cursor = taskstream.DeliveryReplaceEnd, "next"
	m.Update(batch)
	if frame := ansi.Strip(m.renderSubagentOutputOverlay()); !strings.Contains(frame, "previous reply") || m.taskStreamCursors["task"] != "next" || !m.taskStreamWanted["task"] {
		t.Fatalf("empty snapshot lost retained output or live boundary:\n%s", frame)
	}
}

func TestParticipantHistoryRetryRecoversAndFollowsNextActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, v := newParticipantHistoryPane(t, task.StateCompleted)
		sub := newTUIProtocolTaskSubscription()
		service := &subagentRosterTestTaskStreamService{subscription: sub, subscribeRequests: make(chan taskstream.SubscribeRequest, 4)}
		messages := make(chan tea.Msg, 16)
		sender := &ProgramSender{Send: func(msg tea.Msg) { messages <- msg }}
		defer sender.Close()
		m.cfg.TaskStreams, m.cfg.ProgramSender = bindTaskStreamTestClient(t, service), sender
		defer m.closeSubagentOutputOverlay()
		_, retry := m.handleTaskStreamClosed(taskStreamClosedMsg{sessionID: "session", taskID: "task", token: 7, err: errorcode.New(errorcode.Unavailable, "temporary")})
		m.reconcileSubagentOutputTaskStreams()
		if frame := ansi.Strip(m.renderSubagentOutputOverlay()); retry == nil || !strings.Contains(frame, "Retrying participant history") || strings.Contains(frame, "Reconnecting") {
			t.Fatalf("retry:\n%s", frame)
		}
		m.Update(retry())
		opened := receiveTUITaskStreamMessage[taskStreamOpenedMsg](t, messages)
		m.Update(opened)
		if req := <-service.subscribeRequests; !req.HistorySnapshot || !req.Follow || req.Cursor != "" {
			t.Fatalf("retry request: %#v", req)
		}
		for _, d := range []taskstream.Delivery{
			{Kind: taskstream.DeliveryReplaceBegin},
			{Kind: taskstream.DeliveryReplacePage, Events: []eventstream.Envelope{participantHistoryReply("restored reply")}},
			{Kind: taskstream.DeliveryReplaceEnd, Page: 1, NextCursor: "committed"},
		} {
			d.Source, d.SnapshotID = taskstream.SourceReplacement, "snapshot"
			sub.deliveries <- d
			m.Update(receiveTUITaskStreamMessage[taskStreamBatchMsg](t, messages))
		}
		_ = sub.Close()
		m.Update(receiveTUITaskStreamMessage[taskStreamClosedMsg](t, messages))
		if frame := ansi.Strip(m.renderSubagentOutputOverlay()); !strings.Contains(frame, "restored reply") || v.streamRecovering || m.taskStreamWanted["task"] {
			t.Fatalf("recovered:\n%s", frame)
		}
		service.subscription = newTUIProtocolTaskSubscription()
		applySubagentDirectorySnapshotForTest(m, 1, []taskstream.TaskDescriptor{{
			SessionID: "session", TaskID: "task", Kind: task.KindSubagent, Handle: "palo", State: task.StateRunning, Running: true, ActivityID: "next", ParentTool: taskstream.ParentTool{ToolCallID: "spawn"},
		}})
		m.Update(receiveTUITaskStreamMessage[taskStreamOpenedMsg](t, messages))
		if req := <-service.subscribeRequests; !req.Follow || req.Cursor != "committed" || req.HistorySnapshot {
			t.Fatalf("resume: %#v", req)
		}
		m.Update(taskStreamBatchMsg{sessionID: "session", taskID: "task", token: opened.token, cursor: "stale"})
		if m.taskStreamCursors["task"] != "committed" {
			t.Fatal("late cursor replaced committed history")
		}
	})
}

func TestPartialHistoryNeverDowngradesCommittedPane(t *testing.T) {
	m, _ := newParticipantHistoryPane(t, task.StateCompleted)
	turn := "turn"
	apply := func(text string, partial bool) string {
		batch := taskStreamBatchMsg{sessionID: "session", taskID: "task", token: 7, phase: taskstream.DeliveryReplaceBegin, activityID: "turn"}
		m.Update(batch)
		batch.phase = taskstream.DeliveryReplacePage
		if partial {
			batch.events = []eventstream.Envelope{{Kind: eventstream.KindNotice, NoticeKind: eventstream.NoticeKindPartialHistory}}
		}
		reply := participantHistoryReply(text)
		reply.TurnID = turn
		batch.events = append(batch.events, reply)
		m.Update(batch)
		if turn == "new-turn" && (m.taskStreamCursors["task"] != "turn" || strings.Contains(ansi.Strip(m.renderSubagentOutputOverlay()), text)) {
			t.Fatal("replacement escaped before end")
		}
		batch.phase, batch.cursor, batch.events = taskstream.DeliveryReplaceEnd, turn, nil
		m.Update(batch)
		return ansi.Strip(m.renderSubagentOutputOverlay())
	}
	if frame := apply("short reply", true); !strings.Contains(frame, "Partial history") || !strings.Contains(frame, "short reply") {
		t.Fatal(frame)
	}
	if frame := apply("full reply", false); strings.Contains(frame, "Partial history") || !strings.Contains(frame, "full reply") {
		t.Fatal(frame)
	}
	if frame := apply("short reply", true); !strings.Contains(frame, "full reply") || strings.Contains(frame, "short reply") {
		t.Fatal(frame)
	}
	turn = "new-turn"
	if frame := apply("new reply", true); m.taskStreamCursors["task"] != turn || !strings.Contains(frame, "new reply") || !strings.Contains(frame, "Partial history") {
		t.Fatal(frame)
	}
}
