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

func TestLocalInputSurvivesAbortAndRewrittenEcho(t *testing.T) {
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
	if !m.turnRunning() || calls != 0 || m.textarea.Value() != "" || !strings.Contains(frame, "> "+raw) || cmd == nil {
		t.Fatal("unexpected first frame")
	}
	dispatch := submissionDispatchMessageForTest(t, cmd)
	if dispatch.submission.OperationID == "" || len(m.pendingQueue) != 1 || m.pendingQueue[0].displayLine != "  "+raw || countUserNarrativeBlocksForTest(m, raw) != 1 {
		t.Fatal("local block and submission must be identified")
	}
	_, exec := m.Update(dispatch)
	m.Update(exec())
	if calls != 1 || !strings.Contains(ansi.Strip(m.View().Content), raw) {
		t.Fatal("unexpected pre-echo state")
	}
	ack := inputReceiptMsg{result: appserver.CommandResult{OperationID: dispatch.submission.OperationID, SessionID: "s", Outcome: appserver.OutcomeAccepted, Target: appserver.TurnTarget{TurnID: "t"}}}
	m.Update(ack)
	if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, raw) != 1 {
		t.Fatal("acknowledgement changed the local block or retained the send slot")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "> "+raw) {
		t.Fatal("accepted receipt hid local input")
	}
	m.finishLiveTurn(time.Now(), true, nil)
	m.Update(ack)
	if !strings.Contains(ansi.Strip(m.View().Content), "> "+raw) {
		t.Fatal("abort or late receipt hid the unresolved prompt")
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest(dispatch.submission.OperationID, "回传改写"))
	m.Update(ack)
	if len(m.pendingQueue) != 0 {
		t.Fatal("late receipt resurrected input")
	}
	frame = ansi.Strip(m.View().Content)
	t.Logf("after echo calls=%d\n%s", calls, frame)
	if strings.Contains(frame, "回传改写") || strings.Count(frame, raw) != 1 || strings.Contains(frame, "[pending]") || strings.Contains(frame, "[unconfirmed]") {
		t.Fatal("echo render")
	}
}

func TestInputReceiptReleasesCapacityWithoutEcho(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steer   bool
		outcome appserver.Outcome
	}{
		{"ordinary", false, appserver.OutcomeAccepted},
		{"steer", true, appserver.OutcomeCommitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const prompt = "repeat this"
			const total = pendingPromptMaxEntries + 2
			var ids []string
			m := NewModel(Config{
				NoColor: true, NoAnimation: true, RenderFPS: maximumRendererFPS,
				ExecuteLine: func(s Submission) TaskResultMsg {
					if (s.Mode == SubmissionModeActiveTurn) != tc.steer {
						t.Fatalf("unexpected mode %q", s.Mode)
					}
					ids = append(ids, s.OperationID)
					return TaskResultMsg{ContinueRunning: tc.steer}
				},
			})
			m.currentSessionID = "s"
			m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
			if tc.steer {
				m.beginLiveTurn(SubmissionModeDefault, true, time.Now())
			}
			for i := range total {
				_, cmd := m.submitInteractiveLine(prompt, prompt, nil)
				if strings.Contains(m.hint, "Pending input limit reached") {
					t.Fatalf("submission %d blocked after %d confirmed sends: %d entries, %d bytes", i+1, len(ids), len(m.pendingQueue), pendingPromptQueueBytes(m.pendingQueue))
				}
				dispatch := submissionDispatchMessageForTest(t, cmd)
				_, execute := m.Update(dispatch)
				result := execute()
				m.Update(inputReceiptMsg{result: appserver.CommandResult{
					SessionID: "s", OperationID: dispatch.submission.OperationID,
					Outcome: tc.outcome, Target: appserver.TurnTarget{TurnID: "t"},
				}})
				m.Update(result)
			}
			if len(ids) != total || len(m.pendingQueue) != 0 || pendingPromptQueueBytes(m.pendingQueue) != 0 {
				t.Fatalf("sends=%d remaining=%d", len(ids), len(m.pendingQueue))
			}
			for _, id := range []string{ids[total-1], ids[0], ids[total/2]} {
				echo := appliedInputForTest(id, "rewritten")
				m.Update(echo)
				echo.EventID += "-duplicate"
				m.Update(echo)
			}
			if countUserNarrativeBlocksForTest(m, prompt) != total || countUserNarrativeBlocksForTest(m, "rewritten") != 0 {
				t.Fatal("late echoes changed the original transcript")
			}
		})
	}
}

func TestInputReceiptReleasesBytesBesideUnknownSend(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg {
		return TaskResultMsg{}
	}})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
	// Leave room for exactly one small send. The unknown write must never
	// be dropped or silently sent again to make room for the next prompt.
	unknown := pendingPrompt{
		localID: m.allocateSubmissionID(), operationID: "unknown", turnID: "t",
		execLine: strings.Repeat("x", pendingPromptMaxBytes-192), state: pendingPromptUnknown,
	}
	m.pendingQueue = pendingPromptQueue{unknown}
	for range 2 {
		_, cmd := m.submitInteractiveLine("repeat this", "repeat this", nil)
		if strings.Contains(m.hint, "Pending input limit reached") {
			t.Fatal("confirmed input still charged against the byte limit")
		}
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, execute := m.Update(dispatch)
		m.Update(execute())
		m.Update(inputReceiptMsg{result: appserver.CommandResult{
			SessionID: "s", OperationID: dispatch.submission.OperationID,
			Outcome: appserver.OutcomeCommitted, Target: appserver.TurnTarget{TurnID: "t"},
		}})
	}
	for _, target := range []string{"", "another-turn"} {
		m.Update(inputReceiptMsg{result: appserver.CommandResult{
			SessionID: "s", OperationID: unknown.operationID,
			Outcome: appserver.OutcomeAccepted, Target: appserver.TurnTarget{TurnID: target},
		}})
	}
	if len(m.pendingQueue) != 1 || m.pendingQueue[0].operationID != unknown.operationID ||
		m.pendingQueue[0].state != pendingPromptUnknown || pendingPromptQueueBytes(m.pendingQueue) != unknown.bytes() {
		t.Fatal("receipt consumed the wrong write or left the wrong byte count")
	}
}

func TestLocalInputMissingEchoAndRemoteSameText(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(s Submission) TaskResultMsg {
		return TaskResultMsg{}
	}})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
	for i := range 2 {
		_, cmd := m.submitInteractiveLine("again", "again", nil)
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, exec := m.Update(dispatch)
		m.Update(exec())
		if m.turnRunning() || countUserNarrativeBlocksForTest(m, "again") != i+1 {
			t.Fatal("missing echo hid or coalesced a submitted prompt")
		}
	}
	m.Update(appliedInputForTest("other-client", "again"))
	m.Update(UserMessageMsg{Text: "again"})
	if countUserNarrativeBlocksForTest(m, "again") != 4 || len(m.pendingQueue) != 2 {
		t.Fatal("an unrelated operation or uncorrelated message consumed local input")
	}
	second := m.pendingQueue[1].operationID
	m.Update(appliedInputForTest(second, "again"))
	if countUserNarrativeBlocksForTest(m, "again") != 4 || len(m.pendingQueue) != 1 || m.pendingQueue[0].operationID == second {
		t.Fatal("late echo replaced another copy")
	}
}

func TestInputReverseOrder(t *testing.T) {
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

func TestInputRecovery(t *testing.T) {
	calls := 0
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg { calls++; return TaskResultMsg{} }})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, cmd := m.submitInteractiveLine("correct", "correct", nil)
	dispatch := submissionDispatchMessageForTest(t, cmd)
	_, exec := m.Update(dispatch)
	m.Update(exec())
	env := appliedInputForTest(dispatch.submission.OperationID, "correct")
	replace := sessionHistoryReplacementMsg{state: appserver.SessionState{SessionID: "s"}}
	m.Update(replace)
	m.Update(sessionHistoryReadyMsg{})
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 1 || calls != 1 {
		t.Fatal("lost or redispatched input missing from replacement")
	}
	m.Update(replace)
	env.Final = true
	env.Scope = eventstream.ScopeMain
	m.Update(TranscriptEventsMsg{ReconnectReplay: true, Events: projectResumeReplayEvents([]eventstream.Envelope{env})})
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 1 {
		t.Fatal("staging leaked")
	}
	m.Update(sessionHistoryReadyMsg{})
	t.Logf("history committed: blocks=%d pending=%d calls=%d", countUserNarrativeBlocksForTest(m, "correct"), len(m.pendingQueue), calls)
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 0 || calls != 1 {
		t.Fatal("unexpected committed state")
	}
	m = applyACPEnvelopeForTest(t, m, env)
	if countUserNarrativeBlocksForTest(m, "correct") != 1 || len(m.pendingQueue) != 0 || calls != 1 {
		t.Fatal("unexpected duplicate state")
	}
}

func TestInputReceiptRecoveryBeforeEcho(t *testing.T) {
	calls := 0
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg {
		calls++
		return TaskResultMsg{}
	}})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
	var ids []string
	for _, text := range []string{"first", "second", "third"} {
		_, cmd := m.submitInteractiveLine(text, text, nil)
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, execute := m.Update(dispatch)
		m.Update(execute())
		id := dispatch.submission.OperationID
		ids = append(ids, id)
		outcome := appserver.OutcomeAccepted
		if text == "second" {
			outcome = appserver.OutcomeUnknown
		}
		m.Update(inputReceiptMsg{result: appserver.CommandResult{
			OperationID: id, SessionID: "s", Outcome: outcome, Target: appserver.TurnTarget{TurnID: "t"},
		}})
	}
	replace := sessionHistoryReplacementMsg{state: appserver.SessionState{SessionID: "s"}}
	m.Update(replace)
	m.Update(sessionHistoryReadyMsg{})
	frame := ansi.Strip(m.View().Content)
	first, second, third := strings.Index(frame, "> first"), strings.Index(frame, "> second"), strings.Index(frame, "> third")
	if first < 0 || second <= first || third <= second || len(m.pendingQueue) != 1 || m.pendingQueue[0].operationID != ids[1] {
		t.Fatalf("missing history changed input order or pending state: %s", frame)
	}

	// A late live echo binds to the restored block. An earlier history page
	// replaces the corresponding local copy, even with no pending queue slot.
	m.Update(appliedInputForTest(ids[0], "rewritten first"))
	older := NewModel(Config{NoColor: true})
	older.currentSessionID = "s"
	older.Update(appliedInputForTest(ids[2], "historical third"))
	m.prependSessionHistory(older)
	if countUserNarrativeBlocksForTest(m, "first") != 1 || countUserNarrativeBlocksForTest(m, "rewritten first") != 0 ||
		countUserNarrativeBlocksForTest(m, "third") != 0 || countUserNarrativeBlocksForTest(m, "historical third") != 1 {
		t.Fatal("late live or paged echo duplicated local input")
	}

	m.Update(replace)
	env := appliedInputForTest(ids[1], "historical second")
	env.Final, env.Scope = true, eventstream.ScopeMain
	m.Update(TranscriptEventsMsg{ReconnectReplay: true, Events: projectResumeReplayEvents([]eventstream.Envelope{env})})
	if len(m.pendingQueue) != 1 {
		t.Fatal("private history retired the unknown write before commit")
	}
	m.Update(sessionHistoryReadyMsg{})
	if calls != 3 || len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, "historical second") != 1 ||
		countUserNarrativeBlocksForTest(m, "second") != 0 || countUserNarrativeBlocksForTest(m, "first") != 0 {
		t.Fatal("history replacement replayed a write or resurrected a local input")
	}
}

func TestInputPhysicalFrames(t *testing.T) {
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

func TestInputUnknownQueriesOriginalReceiptOnly(t *testing.T) {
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
		t.Fatal("input crossed session boundary")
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

func TestInputUnknownResolvedByReceiptBeforeEcho(t *testing.T) {
	client := &inputLookupForTest{}
	m := NewModel(Config{
		NoColor: true, NoAnimation: true, InputReceipts: client,
		ExecuteLine: func(Submission) TaskResultMsg { return TaskResultMsg{} },
	})
	m.currentSessionID = "s"
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
	_, cmd := m.submitInteractiveLine("question", "question", nil)
	dispatch := submissionDispatchMessageForTest(t, cmd)
	id := dispatch.submission.OperationID
	_, execute := m.Update(dispatch)
	m.Update(execute())
	client.result = appserver.CommandResult{
		OperationID: id, SessionID: "s", Outcome: appserver.OutcomeCommitted,
		Target: appserver.TurnTarget{TurnID: "t"},
	}
	unknown := inputReceiptMsg{result: appserver.CommandResult{SessionID: "s", OperationID: id, Outcome: appserver.OutcomeUnknown}}
	_, lookup := m.Update(unknown)
	if lookup == nil || len(m.pendingQueue) != 1 || m.pendingQueue[0].state != pendingPromptUnknown {
		t.Fatal("unresolved write did not retain its slot for receipt lookup")
	}
	m.Update(lookup())
	if len(client.reads) != 1 || client.reads[0] != id || len(m.pendingQueue) != 0 {
		t.Fatal("confirmed lookup did not retire the original write")
	}
	if _, again := m.Update(unknown); again != nil {
		t.Fatal("late unknown restarted receipt lookup")
	}
	m.Update(inputReceiptMsg{result: appserver.CommandResult{SessionID: "s", OperationID: id, Outcome: appserver.OutcomeRejected}})
	m.Update(appliedInputForTest(id, "late echo"))
	if m.textarea.Value() != "" || countUserNarrativeBlocksForTest(m, "question") != 1 || countUserNarrativeBlocksForTest(m, "late echo") != 0 {
		t.Fatal("late receipt or echo changed the confirmed input")
	}
}

func TestInputIdleRejection(t *testing.T) {
	for _, draft := range []string{"", "new draft"} {
		m := NewModel(Config{NoAnimation: true, NoColor: true, ExecuteLine: func(Submission) TaskResultMsg {
			return TaskResultMsg{Err: appserver.NewOutcomeError(appserver.OutcomeRejected, errors.New("invalid attachment"))}
		}})
		m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
		_, cmd := m.submitLineWithDisplayAndAttachments("question", "question [image #1]", []Attachment{{Name: "file.png", Offset: 8}})
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, execute := m.Update(dispatch)
		m.textarea.SetValue(draft)
		m.Update(execute())
		if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, "question [image #1]") != 0 || !strings.Contains(ansi.Strip(m.View().Content), "invalid attachment") {
			t.Fatalf("unexpected rejection frame: %s", m.View().Content)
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

func TestInputConsecutiveSteers(t *testing.T) {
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
		if strings.Count(ansi.Strip(m.View().Content), "identical steer") != i+1 || countUserNarrativeBlocksForTest(m, "identical steer") != i+1 || len(calls) != i {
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
	duplicate := appliedInputForTest(ids[1], "different text")
	duplicate.EventID = "retransmission"
	m = applyACPEnvelopeForTest(t, m, duplicate)
	if len(m.pendingQueue) != 1 || countUserNarrativeBlocksForTest(m, "different text") != 0 {
		t.Fatal("duplicate consumed a different operation")
	}
	m = applyACPEnvelopeForTest(t, m, appliedInputForTest(ids[0], "identical steer"))
	if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, "identical steer") != 2 {
		t.Fatal("identical successive user messages coalesced")
	}
}

func TestLocalInputDelayedEchoFrame(t *testing.T) {
	const width, height = 90, 22
	raw := "first row\nsecond row\n" + strings.Repeat("project folder\n", 25) + "penultimate row\n29. touchremotecontrol"
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(s Submission) TaskResultMsg {
		if s.Text != raw {
			t.Fatal("dispatch lost the full input")
		}
		return TaskResultMsg{ContinueRunning: true}
	}})
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m.currentSessionID = "s"
	m.textarea.SetValue(raw)
	m.syncInputFromTextarea()
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	frames := []string{m.View().Content}
	dispatch := submissionDispatchMessageForTest(t, cmd)
	_, exec := m.Update(dispatch)
	m.Update(exec())
	id := dispatch.submission.OperationID
	m.Update(inputReceiptMsg{result: appserver.CommandResult{OperationID: id, SessionID: "s", Outcome: appserver.OutcomeAccepted, Target: appserver.TurnTarget{TurnID: "t"}}})
	m.Update(eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "s", ScopeID: "t", TurnID: "t", Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, Content: eventstream.TextContent{Type: "text", Text: "visible output"}}})
	m.drainPendingRenderEvents(time.Now())
	m.flushPendingViewportSync()
	frames = append(frames, m.View().Content)
	frame := ansi.Strip(frames[1])
	t.Logf("before echo\n%s", frame)
	if !strings.Contains(frame, "visible output") {
		t.Fatal("reply obscured while applied event is withheld")
	}
	echo := appliedInputForTest(id, raw)
	m.Update(echo)
	echo.EventID = "duplicate"
	m.Update(echo)
	frames = append(frames, m.View().Content)
	for i, f := range frames {
		plain := ansi.Strip(f)
		for _, part := range []string{"> first row", "second row", "... +25 lines", "penultimate row", "29. touchremotecontrol"} {
			if strings.Count(plain, part) != 1 {
				t.Fatalf("frame %d missing or duplicated %q\n%s", i, part, plain)
			}
		}
		if strings.Contains(plain, "project folder") || strings.Contains(plain, "pending") || strings.Contains(plain, "accepted") || (i > 0 && strings.Index(plain, "visible output") < strings.Index(plain, "29. touchremotecontrol")) {
			t.Fatalf("order or preview in frame %d\n%s", i, plain)
		}
	}
	if len(m.pendingQueue) != 0 || countUserNarrativeBlocksForTest(m, raw) != 1 {
		t.Fatal("echo did not reconcile the original full message")
	}
	updates := renderFullscreenFramesForTest(t, width, height, frames...)
	for i := range frames {
		assertPhysicalFullscreenFrame(t, width, height, frames[i], updates[:i+1])
	}
}

func TestLocalSteerSplitsStreamAndPreservesSnapshotOwner(t *testing.T) {
	for _, split := range []bool{false, true} {
		m := NewModel(Config{
			NoColor: true, NoAnimation: true, StreamTickInterval: time.Second,
			CanSubmitRunningPrompt: func() bool { return true },
			ExecuteLine:            func(Submission) TaskResultMsg { return TaskResultMsg{ContinueRunning: true} },
		})
		m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
		m.currentSessionID = "s"
		m.beginLiveTurn(SubmissionModeDefault, true, time.Now())
		stream := func(id, text string, replacement bool) {
			m.Update(eventstream.Envelope{
				Kind: eventstream.KindSessionUpdate, Scope: eventstream.ScopeMain, SessionID: "s", ScopeID: "t", TurnID: "t",
				Update: eventstream.ContentChunk{
					SessionUpdate: eventstream.UpdateAgentMessage, MessageID: id, Replacement: replacement,
					Content: eventstream.TextContent{Type: "text", Text: text},
				},
			})
		}
		stream("reply", "before guidance", false)
		if !m.pendingRenderEvents.hasAny() {
			t.Fatal("expected buffered delta")
		}
		_, cmd := m.submitInteractiveLine("steer now", "steer now", nil)
		dispatch := submissionDispatchMessageForTest(t, cmd)
		_, exec := m.Update(dispatch)
		m.Update(exec())
		snapshot := "before guidance"
		if split {
			stream("reply", "continued", false)
			snapshot += "continued"
		}
		// The Host repairs the prior message before emitting the applied input.
		stream("reply", snapshot, true)
		stream("next", "after guidance", false)
		m.drainPendingRenderEvents(time.Now())
		m.flushPendingViewportSync()
		assertMainTurnDocumentOrder(t, m, "before guidance", "steer now", "after guidance")
		before := m.mainTimelineTailID
		ack := appliedInputForTest(dispatch.submission.OperationID, "steer now")
		m.Update(ack)
		m.Update(ack)
		if m.mainTimelineTailID != before || before == "" || len(m.pendingQueue) != 0 {
			t.Fatal("late echo split active reply")
		}
		frame := ansi.Strip(m.View().Content)
		if strings.Count(frame, "before guidance") != 1 || strings.Count(frame, "steer now") != 1 || strings.Count(frame, "after guidance") != 1 || (split && strings.Index(frame, "continued") < strings.Index(frame, "steer now")) {
			t.Fatalf("split=%v\n%s", split, frame)
		}
	}
}

func TestRemoteUserInputClosesSnapshotTargets(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 22})
	message := TranscriptEvent{
		Kind: TranscriptEventNarrative, Scope: ACPProjectionMain, TurnID: "t",
		NarrativeKind: TranscriptNarrativeAssistant, MessageID: "reused", Text: "remote before",
	}
	m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{message}})
	m.Update(appliedInputForTest("remote", "remote input"))
	message.Text, message.Replacement = "remote after", true
	m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{message}})
	m.drainPendingRenderEvents(time.Now())
	m.flushPendingViewportSync()
	assertMainTurnDocumentOrder(t, m, "remote before", "remote input", "remote after")
}

func TestUserMessageFoldClicks(t *testing.T) {
	const w, h = 90, 32
	raw := "first\nsecond\n" + strings.Repeat("middle\n", 17) + "last pair\nend"
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg { return TaskResultMsg{ContinueRunning: true} }})
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	_, cmd := m.submitInteractiveLine(raw, raw, nil)
	dispatch := submissionDispatchMessageForTest(t, cmd)
	_, exec := m.Update(dispatch)
	m.Update(exec())
	var frames []string
	click := func(text string) {
		t.Helper()
		frame := ansi.Strip(m.View().Content)
		for y, line := range strings.Split(frame, "\n") {
			if x := strings.Index(line, text); x >= 0 {
				mouse := tea.Mouse{Button: tea.MouseLeft, X: x, Y: y}
				m.Update(tea.MouseClickMsg(mouse))
				m.Update(tea.MouseReleaseMsg(mouse))
				return
			}
		}
		t.Fatalf("no click target %q\n%s", text, frame)
	}
	frames = append(frames, m.View().Content)
	click("... +17 lines")
	m.Update(appliedInputForTest(dispatch.submission.OperationID, "rewritten"))
	frames = append(frames, m.View().Content)
	if strings.Count(ansi.Strip(frames[1]), "middle") != 17 || strings.Contains(frames[1], "... +17 lines") {
		t.Fatalf("expanded\n%s", frames[1])
	}
	click("middle")
	frames = append(frames, m.View().Content)
	for _, i := range []int{0, 2} {
		if strings.Count(frames[i], "... +17 lines") != 1 || strings.Contains(frames[i], "middle") {
			t.Fatalf("collapsed\n%s", frames[i])
		}
	}
	if countUserNarrativeBlocksForTest(m, raw) != 1 {
		t.Fatal("fold lost original input")
	}
	updates := renderFullscreenFramesForTest(t, w, h, frames...)
	for i := range frames {
		assertPhysicalFullscreenFrame(t, w, h, frames[i], updates[:i+1])
	}
}

func TestUserMessageFoldCountsWrappedRows(t *testing.T) {
	m := NewModel(Config{NoColor: true})
	block := NewUserNarrativeBlock(strings.Repeat("好", 60))
	rows := block.Render(m.blockRenderContext(23))
	if len(rows) != 5 || !strings.Contains(rows[2].Plain, "... +2 lines") {
		t.Fatalf("six rows: %#v", rows)
	}
	rows = block.Render(m.blockRenderContext(27))
	if len(rows) != 5 || rows[2].ClickToken != "" || strings.Contains(rows[2].Plain, "lines") {
		t.Fatalf("five rows: %#v", rows)
	}
}
