package tuiapp

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestContinueRunningDoesNotRenderMidTurnUserLine(t *testing.T) {
	t.Parallel()

	model := NewModel(Config{NoColor: true, NoAnimation: true})
	model.pendingQueue = append(model.pendingQueue, pendingPrompt{
		execLine:    "steer after this step",
		displayLine: "steer after this step",
		state:       pendingPromptDispatched,
	})

	next, _ := model.handleTaskResultMsg(TaskResultMsg{ContinueRunning: true})
	model = next.(*Model)
	if got := countUserNarrativeBlocksForTest(model, "steer after this step"); got != 0 {
		t.Fatalf("user prompt blocks after ContinueRunning = %d, want 0 until insertion echo", got)
	}
	if len(model.pendingQueue) != 1 || model.pendingQueue[0].state != pendingPromptDispatched {
		t.Fatalf("pendingQueue = %#v, want awaiting insertion echo", model.pendingQueue)
	}
}

func TestPendingImageRendersAsOrdinaryUserMessageOnGatewayEcho(t *testing.T) {
	t.Parallel()

	const display = "inspect this [image #1]"
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	model.pendingQueue = append(model.pendingQueue, pendingPrompt{
		operationID: "photo", execLine: "inspect this",
		displayLine: display,
		attachments: []Attachment{{Name: "shot.png", Offset: len([]rune("inspect this"))}},
		state:       pendingPromptDispatched,
	})

	model = applyACPEnvelopeForTest(t, model, appliedInputForTest("photo", display))
	if got := countUserNarrativeBlocksForTest(model, display); got != 1 {
		t.Fatalf("image user prompt blocks = %d, want one ordinary user message", got)
	}
	if len(model.pendingQueue) != 0 {
		t.Fatalf("pendingQueue after image user echo = %#v, want empty", model.pendingQueue)
	}
	if model.hint != "" {
		t.Fatalf("hint after image user echo = %q, want no scheduling notice", model.hint)
	}
}

func TestPendingQueueAbortRetainsUnsentAndUnconfirmed(t *testing.T) {
	t.Parallel()

	queue := pendingPromptQueue{
		{operationID: "queued-op", execLine: "queued later", displayLine: "queued later", state: pendingPromptQueued},
		{operationID: "steer-op", execLine: "steer now", displayLine: "steer now", state: pendingPromptDispatched},
	}

	next, hasNext := queue.onTurnEnd(true)
	if hasNext || next.displayLine != "" || next.execLine != "" {
		t.Fatalf("onTurnEnd(abort) next = %#v/%v, want none", next, hasNext)
	}
	if len(queue) != 2 || !queue[0].canDispatchAfterIdle() || queue[1].state != pendingPromptUnknown {
		t.Fatalf("pending queue after abort = %#v, want queued and unconfirmed entries", queue)
	}
}

func TestActiveTurnPromptAbortWithoutEchoClearsPending(t *testing.T) {
	t.Parallel()

	const prompt = "steer after this step"
	cases := []struct {
		name string
		msg  TaskResultMsg
	}{
		{name: "cancelled", msg: TaskResultMsg{Interrupted: true}},
		{name: "failed", msg: TaskResultMsg{Err: errors.New("model step failed")}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			model := NewModel(Config{NoColor: true, NoAnimation: true})
			model.beginLiveTurn(SubmissionModeDefault, false, time.Unix(130, 0))
			model.pendingQueue = append(model.pendingQueue, pendingPrompt{
				execLine:    prompt,
				displayLine: prompt,
				state:       pendingPromptDispatched,
			})

			next, _ := model.handleTaskResultMsg(TaskResultMsg{ContinueRunning: true})
			model = next.(*Model)
			if model.pendingQueue[0].state != pendingPromptDispatched {
				t.Fatalf("pendingQueue after ContinueRunning = %#v, want awaiting insertion echo", model.pendingQueue)
			}

			next, _ = model.handleTaskResultMsg(tc.msg)
			model = next.(*Model)
			if got := countUserNarrativeBlocksForTest(model, prompt); got != 0 {
				t.Fatalf("user prompt blocks after %s = %d, want 0 without insertion echo", tc.name, got)
			}
			if len(model.pendingQueue) != 0 {
				t.Fatalf("pendingQueue after %s = %#v, want abort to drop unconsumed mid-turn prompt", tc.name, model.pendingQueue)
			}
			if model.pendingQueue.visibleCount() != 0 {
				t.Fatalf("visible pending after %s = %d, want 0", tc.name, model.pendingQueue.visibleCount())
			}

			model = applyACPEnvelopeForTest(t, model, eventstream.Envelope{
				Kind:      eventstream.KindSessionUpdate,
				SessionID: "session-1",
				ScopeID:   "session-1",
				TurnID:    "turn-1",
				Update: eventstream.ContentChunk{
					SessionUpdate: eventstream.UpdateUserMessage,
					Content:       eventstream.TextContent{Type: "text", Text: prompt},
				},
			})
			if got := countUserNarrativeBlocksForTest(model, prompt); got != 1 {
				t.Fatalf("user prompt blocks after late echo = %d, want ordinary durable user line", got)
			}
		})
	}
}

func TestEscCancelledLifecycleClearsPendingWithoutEcho(t *testing.T) {
	t.Parallel()

	const prompt = "steer after this step"
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	model.beginLiveTurn(SubmissionModeDefault, false, time.Unix(130, 0))
	model.pendingQueue = append(model.pendingQueue, pendingPrompt{
		execLine:    prompt,
		displayLine: prompt,
		state:       pendingPromptDispatched,
	})

	next, _ := model.handleTaskResultMsg(TaskResultMsg{ContinueRunning: true})
	model = next.(*Model)
	model = applyACPEnvelopeForTest(t, model, eventstream.TurnCancelled("handle-1", "run-1", "turn-1", "interrupted", time.Unix(131, 0)))
	if model.turnRunning() {
		t.Fatal("turn still running after cancelled lifecycle")
	}
	if got := countUserNarrativeBlocksForTest(model, prompt); got != 0 {
		t.Fatalf("user prompt blocks after Esc cancel = %d, want 0", got)
	}
	if len(model.pendingQueue) != 0 || model.pendingQueue.visibleCount() != 0 {
		t.Fatalf("pendingQueue after Esc cancel = %#v, want empty", model.pendingQueue)
	}
}

func TestCanonicalUserEventConsumesOnlyDispatchedPrompt(t *testing.T) {
	t.Parallel()
	const text = "same prompt"
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	model.pendingQueue = pendingPromptQueue{
		{localID: 1, execLine: text, state: pendingPromptQueued},
		{localID: 2, execLine: text, state: pendingPromptDispatchScheduled},
		{operationID: "op3", localID: 3, execLine: text, state: pendingPromptDispatched},
		{operationID: "op4", localID: 4, execLine: text, state: pendingPromptDispatched},
	}
	event := TranscriptEvent{Kind: TranscriptEventNarrative, Scope: ACPProjectionMain,
		ScopeID: "session-1", TurnID: "turn-1", SourceEventID: "user-1", InputStatus: "applied", InputOperationID: "op3",
		NarrativeKind: TranscriptNarrativeUser, Text: text, Final: true}
	model.Update(TranscriptEventsMsg{Events: []TranscriptEvent{event}})
	if len(model.pendingQueue) != 3 || model.pendingQueue[0].localID != 1 || model.pendingQueue[1].localID != 2 || model.pendingQueue[2].localID != 4 {
		t.Fatalf("pending after event = %#v, want only first dispatched entry removed", model.pendingQueue)
	}
	model.Update(TranscriptEventsMsg{Events: []TranscriptEvent{event}})
	if len(model.pendingQueue) != 3 {
		t.Fatalf("pending after retransmission = %#v, want no further consumption", model.pendingQueue)
	}
	if got := countUserNarrativeBlocksForTest(model, text); got != 1 {
		t.Fatalf("user blocks after retransmission = %d, want one", got)
	}
	event.SourceEventID = "user-2"
	event.InputOperationID = "op4"
	model.Update(TranscriptEventsMsg{Events: []TranscriptEvent{event}})
	if len(model.pendingQueue) != 2 || model.pendingQueue[0].localID != 1 || model.pendingQueue[1].localID != 2 {
		t.Fatalf("pending after distinct event = %#v, want undispatched entries preserved", model.pendingQueue)
	}
	if got := countUserNarrativeBlocksForTest(model, text); got != 2 {
		t.Fatalf("user blocks after distinct event = %d, want two", got)
	}
}

func TestRejectedEchoRacePreservesUnsentIdenticalInputs(t *testing.T) {
	for _, outcome := range []appserver.Outcome{appserver.OutcomeRejected, appserver.OutcomeConflicted} {
		t.Run(string(outcome), func(t *testing.T) {
			m := NewModel(Config{NoColor: true, NoAnimation: true})
			const text = "same input"
			m.pendingQueue = pendingPromptQueue{
				{localID: 1, execLine: text, state: pendingPromptQueued},
				{localID: 2, execLine: text, state: pendingPromptDispatchScheduled},
				{localID: 3, execLine: text, state: pendingPromptDispatched},
			}
			m.Update(UserMessageMsg{Text: text})
			m.handleFailedSubmission(Submission{localID: 3, Text: text}, outcome)
			if len(m.pendingQueue) != 2 || m.pendingQueue[0].localID != 1 || m.pendingQueue[1].localID != 2 {
				t.Fatalf("failed submission consumed unsent input: %#v", m.pendingQueue)
			}
			if m.textarea.Value() != text {
				t.Fatalf("failed draft = %q, want %q", m.textarea.Value(), text)
			}
			if got := countUserNarrativeBlocksForTest(m, text); got != 1 {
				t.Fatalf("observed user messages = %d, want one", got)
			}
		})
	}
}

func TestQueueAdmissionKeepsComposerAtCapacity(t *testing.T) {
	for _, entriesFull := range []bool{false, true} {
		m := NewModel(Config{NoColor: true, NoAnimation: true, CanSubmitRunningPrompt: func() bool { return false }, ExecuteLine: func(Submission) TaskResultMsg {
			t.Fatal("queue rejection attempted a send")
			return TaskResultMsg{}
		}})
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
		m.beginLiveTurn(SubmissionModeDefault, false, time.Now())
		count, text := 1, strings.Repeat("x", pendingPromptMaxBytes-128)
		if entriesFull {
			count, text = pendingPromptMaxEntries, "waiting"
		}
		for i := range count {
			if !m.pendingQueue.enqueue(pendingPromptEnqueueOptions{localID: m.allocateSubmissionID(), operationID: fmt.Sprint(i), execLine: text, deferUntilIdle: true}) {
				t.Fatal("could not fill queue")
			}
		}
		m.restoreHistoryEntry("a new prompt with an attachment", []inputAttachment{{Kind: attachmentKindImage, Name: "draft.png", Offset: 5}})
		original := m.textarea.Value()
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if len(m.pendingQueue) != count || m.pendingQueue[0].operationID != "0" || m.textarea.Value() != original || len(m.inputAttachments) != 1 || !strings.Contains(m.hint, "Pending input limit reached") {
			t.Fatalf("rejection did not preserve queue and composer (entry limit=%t, count=%d, composer=%q, hint=%q)", entriesFull, len(m.pendingQueue), m.textarea.Value(), m.hint)
		}
		if len(m.history) != 0 || len(m.submissionDispatches) != 0 {
			t.Fatal("rejected prompt entered history or was scheduled")
		}
	}
}

func TestDeferredSubmissionKeepsItsSlotAtCapacity(t *testing.T) {
	var sent []Submission
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(s Submission) TaskResultMsg {
		sent = append(sent, s)
		return TaskResultMsg{}
	}})
	for i := range pendingPromptMaxEntries {
		m.pendingQueue.enqueue(pendingPromptEnqueueOptions{localID: m.allocateSubmissionID(), operationID: fmt.Sprint(i), execLine: "queued prompt", deferUntilIdle: true})
	}
	m.textarea.SetValue("new draft")
	m.beginLiveTurn(SubmissionModeDefault, false, time.Now())
	dispatch := submissionDispatchMessageForTest(t, m.finishLiveTurn(time.Now(), false, nil))
	m.sessionObservationRecovering = true
	m.Update(dispatch)
	if !m.pendingQueue[0].canDispatchAfterIdle() || m.pendingQueue[0].operationID != "0" || len(m.pendingQueue) != pendingPromptMaxEntries || m.textarea.Value() != "new draft" || len(sent) != 0 {
		t.Fatal("dispatch during recovery lost or reordered queued input, or changed composer")
	}
	m.sessionObservationRecovering = false
	m.stopLiveTurn()
	pending, _ := m.pendingQueue.nextDeferred()
	_, cmd := m.submitPendingPromptAsIdle(pending)
	_, execute := m.Update(submissionDispatchMessageForTest(t, cmd))
	m.Update(execute())
	if len(sent) != 1 || sent[0].OperationID != "0" || len(m.pendingQueue) != pendingPromptMaxEntries || m.textarea.Value() != "new draft" {
		t.Fatal("retry did not dispatch the original operation and preserve composer and queue")
	}
}
