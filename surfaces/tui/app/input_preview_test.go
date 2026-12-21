package tuiapp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func appliedInputForTest(id, text string) eventstream.Envelope {
	return eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "s", ScopeID: "t", TurnID: "t", EventID: "event-" + id, InputOperationID: id, InputStatus: "applied", Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateUserMessage, Content: eventstream.TextContent{Type: "text", Text: text}}}
}

func TestPendingPromptPreviewDeliveryCue(t *testing.T) {
	m := NewModel(Config{NoColor: true})
	for state, cue := range map[pendingPromptState]string{
		pendingPromptQueued: "[queued]", pendingPromptDispatchScheduled: "[pending]",
		pendingPromptDispatched: "[pending]", pendingPromptAccepted: "[pending]", pendingPromptUnknown: "[unconfirmed]",
	} {
		rows := (pendingPrompt{operationID: "op", displayLine: "请检查这段中文占位文本", state: state}).preview(m.blockRenderContext(80))
		if plain := joinRenderedPlain(rows); !strings.Contains(plain, cue+" 请检查这段中文占位文本") {
			t.Fatalf("state %v preview = %q, want prompt with %s cue", state, plain, cue)
		}
	}
}

func TestInputPreviewUntilRewrittenEcho(t *testing.T) {
	const raw = "原始问题"
	calls := 0
	m := NewModel(Config{NoColor: true, ExecuteLine: func(s Submission) TaskResultMsg { calls++; return TaskResultMsg{ContinueRunning: true} }})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 22})
	m.currentSessionID = "s"
	m.textarea.SetValue("  " + raw)
	m.syncInputFromTextarea()
	if !strings.Contains(ansi.Strip(m.View().Content), raw) {
		t.Fatal("missing initial draft")
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	frame := ansi.Strip(m.View().Content)
	t.Logf("Enter: running=%v calls=%d composer=%q pending=%d\n%s", m.turnRunning(), calls, m.textarea.Value(), len(m.pendingQueue), frame)
	if !m.turnRunning() || calls != 0 || m.textarea.Value() != "" || !strings.Contains(frame, "[pending] "+raw) || cmd == nil {
		t.Fatal("unexpected first frame")
	}
	dispatch := submissionDispatchMessageForTest(t, cmd)
	if dispatch.submission.OperationID == "" || len(m.pendingQueue) != 1 || m.pendingQueue[0].displayLine != "  "+raw || countUserNarrativeBlocksForTest(m, raw) != 0 {
		t.Fatal("preview must be identified and local")
	}
	_, exec := m.Update(dispatch)
	m.Update(exec())
	if calls != 1 || !strings.Contains(ansi.Strip(m.View().Content), raw) {
		t.Fatal("unexpected pre-echo state")
	}
	ack := inputReceiptMsg{result: appserver.CommandResult{OperationID: dispatch.submission.OperationID, SessionID: "s", Outcome: appserver.OutcomeAccepted, Target: appserver.TurnTarget{TurnID: "t"}}}
	m.Update(ack)
	if len(m.pendingQueue) != 1 || m.pendingQueue[0].state != pendingPromptAccepted || countUserNarrativeBlocksForTest(m, raw) != 0 {
		t.Fatal("ACK is not a durable echo")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "[pending] "+raw) {
		t.Fatal("accepted receipt cleared pending cue before the echo")
	}
	m.finishLiveTurn(time.Now(), true, nil)
	m.Update(ack)
	if !strings.Contains(ansi.Strip(m.View().Content), "[unconfirmed] "+raw) {
		t.Fatal("abort or late receipt hid the unresolved prompt")
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest(dispatch.submission.OperationID, "回传改写"))
	m.Update(ack)
	if len(m.pendingQueue) != 0 {
		t.Fatal("late receipt resurrected preview")
	}
	frame = ansi.Strip(m.View().Content)
	t.Logf("after echo calls=%d\n%s", calls, frame)
	if !strings.Contains(frame, "回传改写") || strings.Contains(frame, raw) || strings.Contains(frame, "[pending]") || strings.Contains(frame, "[unconfirmed]") {
		t.Fatal("echo render")
	}
}

func TestInputPreviewReverseOrder(t *testing.T) {
	m := NewModel(Config{NoColor: true})
	for i, name := range []string{"a.png", "b.png"} {
		m.pendingQueue = append(m.pendingQueue, pendingPrompt{operationID: []string{"operation-a", "operation-b"}[i], localID: uint64(i + 1), execLine: "same", displayLine: "same", attachments: []Attachment{{Name: name}}, state: pendingPromptDispatched})
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest("operation-b", "same"))
	if len(m.pendingQueue) != 1 || m.pendingQueue[0].localID != 1 {
		t.Fatalf("pending=%+v", m.pendingQueue)
	}
	t.Logf("B arrived first, still pending=%s", m.pendingQueue[0].attachments[0].Name)
	replay := appliedInputForTest("operation-b", "same")
	replay.EventID = "projected-again"
	m = applyACPEnvelopeForTest(t, m, replay)
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest("operation-a", "changed"))
	t.Logf("after duplicate B and rewritten A pending=%d, same=%d changed=%d", len(m.pendingQueue), countUserNarrativeBlocksForTest(m, "same"), countUserNarrativeBlocksForTest(m, "changed"))
	if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, "same") != 1 || countUserNarrativeBlocksForTest(m, "changed") != 1 {
		t.Fatal("unexpected observed state")
	}
}

func TestInputPreviewRecovery(t *testing.T) {
	calls := 0
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg { calls++; return TaskResultMsg{} }})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.pendingQueue = pendingPromptQueue{{operationID: "steer-id", localID: 1, execLine: "correct", displayLine: "correct", state: pendingPromptDispatched}}
	m.Update(sessionHistoryReplacementMsg{state: appserver.SessionState{SessionID: "s"}})
	env := appliedInputForTest("steer-id", "correct")
	env.Final = true
	env.Scope = eventstream.ScopeMain
	m.Update(TranscriptEventsMsg{ReconnectReplay: true, Events: projectResumeReplayEvents([]eventstream.Envelope{env})})
	if countUserNarrativeBlocksForTest(m, "correct") != 0 {
		t.Fatal("staging leaked")
	}
	m.Update(sessionHistoryReadyMsg{})
	t.Logf("history committed: blocks=%d pending=%d calls=%d", countUserNarrativeBlocksForTest(m, "correct"), len(m.pendingQueue), calls)
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 0 || calls != 0 {
		t.Fatal("unexpected committed state")
	}
	m = applyACPEnvelopeForTest(t, m, env)
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 0 || calls != 0 {
		t.Fatal("unexpected duplicate state")
	}
}

func TestInputPreviewPhysicalFrames(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {35, 16}} {
		w, h := size[0], size[1]
		m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg { return TaskResultMsg{} }})
		m.Update(tea.WindowSizeMsg{Width: w, Height: h})
		m.textarea.SetValue("中文")
		m.syncInputFromTextarea()
		frames := []string{m.View().Content}
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		frames = append(frames, m.View().Content)
		dispatch := submissionDispatchMessageForTest(t, cmd)
		m.Update(dispatch)
		m = applyACPEnvelopeForTest(t, m, appliedInputForTest(dispatch.submission.OperationID, "中文"))
		frames = append(frames, m.View().Content)
		terminal := cvt.NewSafeEmulator(w, h)
		t.Cleanup(func() { _ = terminal.Close() })
		for i, output := range renderFullscreenFramesForTest(t, w, h, frames...) {
			if _, err := terminal.Write([]byte(output)); err != nil {
				t.Fatal(err)
			}
			got := trimPhysicalFramePadding(ansi.Strip(terminal.Render()))
			want := trimPhysicalFramePadding(ansi.Strip(frames[i]))
			if got != want {
				t.Fatalf("frame %d mismatch: %s vs %s", i, got, want)
			}
			seen := strings.Contains(got, "中文")
			t.Logf("%dx%d frame=%d visible=%v", w, h, i, seen)
			if !seen || strings.Count(got, "中文") != 1 {
				t.Fatal("unexpected prompt visibility")
			}
		}
	}
}

func TestViewportUserEchoAfterAssistantInCurrentFrame(t *testing.T) {
	for _, still := range []bool{false, true} {
		m := NewModel(Config{NoAnimation: still, NoColor: true})
		m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
		m = applyACPEnvelopeForTest(t, m, appliedInputForTest("one", "first"))
		m = applyACPEnvelopeForTest(t, m, eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "s", TurnID: "t", ScopeID: "t", EventID: "answer", Final: true, Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, Content: eventstream.TextContent{Type: "text", Text: "first answer"}}})
		turn := requireMainACPTurnBlockForTest(t, m)
		m.syncViewportContent()
		if turn.followedByUser || !m.viewportEntryOrderMatchesDocument() {
			t.Fatal("invalid initial timeline")
		}
		// No local preview, timer, resize or animation can invalidate the cache for us.
		env := appliedInputForTest("two", "第二轮问题")
		env.TurnID, env.ScopeID = "second", "second"
		m = applyACPEnvelopeForTest(t, m, env)
		if !turn.followedByUser || !m.viewportEntryOrderMatchesDocument() || strings.Count(ansi.Strip(m.View().Content), "第二轮问题") != 1 {
			t.Fatalf("NoAnimation=%v doc=%d cache=%d frame=%s", still, m.doc.Len(), len(m.viewportRenderEntries), m.View().Content)
		}
	}
}

type inputLookupForTest struct {
	result appserver.CommandResult
	reads  []string
}

func (c *inputLookupForTest) Operation(_ context.Context, id string) (appserver.CommandResult, error) {
	c.reads = append(c.reads, id)
	return c.result, nil
}

func TestInputPreviewUnknownQueriesOriginalReceiptOnly(t *testing.T) {
	client := &inputLookupForTest{result: appserver.CommandResult{OperationID: "op", SessionID: "a", Outcome: appserver.OutcomeUnknown}}
	m := NewModel(Config{NoAnimation: true, NoColor: true, InputReceipts: client, ExecuteLine: func(Submission) TaskResultMsg { t.Fatal("replayed an uncertain write"); return TaskResultMsg{} }})
	m.currentSessionID = "a"
	m.pendingQueue = pendingPromptQueue{{localID: 1, operationID: "op", initial: true, execLine: "question", state: pendingPromptDispatched}}
	_, lookup := m.Update(inputReceiptMsg{result: client.result})
	if lookup == nil || lookup() != nil || len(client.reads) != 1 || client.reads[0] != "op" {
		t.Fatal("unknown must query only the original receipt")
	}
	m.saveSessionDraft()
	m.currentSessionID = "b"
	m.restoreSessionDraft()
	if len(m.pendingQueue) != 0 {
		t.Fatal("preview crossed session boundary")
	}
	m.currentSessionID = "a"
	m.restoreSessionDraft()
	if len(m.pendingQueue) != 1 || m.pendingQueue[0].state != pendingPromptUnknown || m.textarea.Value() != "" {
		t.Fatal("lost or retriable pending input")
	}
	if _, ok := m.pendingQueue.nextDeferred(); ok {
		t.Fatal("redispatch after reconnect")
	}
	foreign := client.result
	foreign.SessionID, foreign.Outcome = "b", appserver.OutcomeRejected
	m.Update(inputReceiptMsg{result: foreign})
	if len(m.pendingQueue) != 1 {
		t.Fatal("different session consumed unknown input")
	}
	client.result.Outcome = appserver.OutcomeRejected
	m.Update(m.lookupInputReceipt("op")())
	if len(m.pendingQueue) != 0 || m.textarea.Value() != "question" {
		t.Fatal("proven rejection did not restore draft")
	}
}

func TestInputPreviewIdleRejection(t *testing.T) {
	for _, draft := range []string{"", "new draft"} {
		m := NewModel(Config{NoAnimation: true, NoColor: true, ExecuteLine: func(Submission) TaskResultMsg {
			return TaskResultMsg{Err: appserver.NewOutcomeError(appserver.OutcomeRejected, errors.New("invalid attachment"))}
		}})
		_, cmd := m.submitLineWithDisplayAndAttachments("question", "question [image #1]", []Attachment{{Name: "file.png", Offset: 8}})
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, execute := m.Update(dispatch)
		m.textarea.SetValue(draft)
		m.Update(execute())
		if len(m.pendingQueue) != 0 {
			t.Fatal("rejected preview retained")
		}
		if draft != "" {
			if m.textarea.Value() != draft || len(m.inputAttachments) != 0 {
				t.Fatal("new draft overwritten")
			}
		} else if !strings.Contains(m.textarea.Value(), "question") || len(m.inputAttachments) != 1 {
			t.Fatal("lost original rejected draft or image")
		}
	}
}

func TestInputPreviewConsecutiveSteers(t *testing.T) {
	var calls []string
	m := NewModel(Config{NoColor: true, NoAnimation: true, CanSubmitRunningPrompt: func() bool { return true }, ExecuteLine: func(s Submission) TaskResultMsg {
		if s.Mode != SubmissionModeActiveTurn {
			t.Fatal("steer started a new Turn")
		}
		calls = append(calls, s.OperationID)
		return TaskResultMsg{ContinueRunning: true}
	}})
	m.Update(tea.WindowSizeMsg{Width: 96, Height: 26})
	m.beginLiveTurn(SubmissionModeDefault, true, time.Now())
	var ids []string
	for i := range 2 {
		m.textarea.SetValue("identical steer")
		m.syncInputFromTextarea()
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if strings.Count(ansi.Strip(m.View().Content), "identical steer") != i+1 || len(calls) != i {
			t.Fatal("missing steer in pre-dispatch frame")
		}
		dispatch := submissionDispatchMessageForTest(t, cmd)
		ids = append(ids, dispatch.submission.OperationID)
		_, exec := m.Update(dispatch)
		m.Update(exec())
		if _, again := m.Update(dispatch); again != nil {
			t.Fatal("late timer dispatched twice")
		}
	}
	if len(calls) != 2 || ids[0] == "" || ids[0] == ids[1] || calls[0] != ids[0] || calls[1] != ids[1] {
		t.Fatal("lost steer identity")
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest(ids[1], "identical steer"))
	if len(m.pendingQueue) != 1 || m.pendingQueue[0].operationID != ids[0] {
		t.Fatal("later echo stole first input")
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest(ids[0], "identical steer"))
	if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, "identical steer") != 2 {
		t.Fatal("identical successive user messages coalesced")
	}
}
