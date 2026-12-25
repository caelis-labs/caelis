package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestCompactionFirstResumedRequestIncludesQueuedInputs(t *testing.T) {
	for _, mode := range []string{"async", "sync"} {
		t.Run(mode, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.compaction.Async.Enabled = mode == "async"
			entered, finish := make(chan struct{}), make(chan struct{})
			releaseCheckpoint := sync.OnceFunc(func() { close(finish) })
			defer releaseCheckpoint()
			h.store.beforeCheckpoint = func() { close(entered); <-finish }
			const correction = "Withdraw approval to publish."
			persisting, proceed := make(chan struct{}), make(chan struct{})
			releaseInput := sync.OnceFunc(func() { close(proceed) })
			defer releaseInput()
			holdFirstInput := sync.OnceFunc(func() { close(persisting); <-proceed })
			h.store.beforeInput = func(event *session.Event) {
				if session.EventText(event) == correction {
					holdFirstInput()
				}
			}
			assembled, dispatch := make(chan struct{}), make(chan struct{})
			releaseDispatch := sync.OnceFunc(func() { close(dispatch) })
			defer releaseDispatch()
			holdFirstAssembly := sync.OnceFunc(func() { close(assembled); <-dispatch })
			h.instructions = func(_ context.Context, summaryID string) (string, func(context.Context) error, error) {
				if summaryID == "" {
					return "", nil, nil
				}
				return "", func(context.Context) error { holdFirstAssembly(); return nil }, nil
			}
			run := h.run(t)
			if mode == "async" {
				next := h.startCandidate(t)
				h.completeCandidate(t, next.scope)
				h.llm.responses <- asyncToolResponse("second")
				receiveSnapshotValue(t, h.secondTool)
				close(h.releaseSecond)
			} else {
				receiveSnapshotValue(t, h.llm.foreground)
				second := asyncToolResponse("first")
				second.response.Usage = model.Usage{Reported: true, PromptTokens: 9100, TotalTokens: 9100}
				h.llm.responses <- second
				request := receiveSnapshotValue(t, h.llm.background).request
				if request.Messages[len(request.Messages)-1].TextContent() != syncCompactionPrompt {
					t.Fatal("expected synchronous recovery")
				}
				h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			}

			receiveSnapshotValue(t, entered)
			user := agent.Submission{Kind: agent.SubmissionKindConversation, Text: correction}
			mail := agent.Submission{Kind: agent.SubmissionKindAgentCommunication, Actor: session.ActorRef{Kind: session.ActorKindParticipant, ID: "green"}, Text: "audit complete"}
			if err := run.Handle.Submit(user); err != nil {
				t.Fatal(err)
			}
			releaseCheckpoint()
			receiveSnapshotValue(t, persisting)
			for _, input := range []agent.Submission{mail, user} {
				if err := run.Handle.Submit(input); err != nil {
					t.Fatal(err)
				}
			}
			releaseInput()
			receiveSnapshotValue(t, assembled)
			const latest = "Send me the draft first."
			if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: latest}); err != nil {
				t.Fatal(err)
			}
			releaseDispatch()
			first := receiveSnapshotValue(t, h.llm.foreground).request
			texts := requestMessageTexts(first)
			if len(texts) < 6 || !strings.Contains(texts[0], "CONTEXT CHECKPOINT") || texts[1] != "continue fixture" ||
				!slices.Equal(texts[len(texts)-4:], []string{correction, "audit complete\n\nFrom: green", correction, latest}) {
				t.Fatalf("resumed request = %q", texts)
			}
			h.llm.responses <- asyncTextResponse("done", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
			loaded := h.load(t)
			var resumedReceipts int
			for _, event := range loaded.Events {
				if compact.IsCompactEvent(event) {
					resumedReceipts = 0
				} else if session.IsModelInvocationReceipt(event) && event.Meta["caelis"].(map[string]any)["sdk"].(map[string]any)["invocation_kind"] == "chat" {
					resumedReceipts++
				}
			}
			if resumedReceipts != 1 {
				t.Fatalf("foreground invocation receipts after checkpoint = %d, want 1", resumedReceipts)
			}
			if mode == "async" {
				events := mainInvocationEvents(loaded.Events)
				var mailSeq uint64
				for _, event := range events {
					if session.IsAgentCommunicationProtocol(event) {
						mailSeq = event.Seq
					}
				}
				if mailSeq == 0 || verifiedSampledThrough(events) < mailSeq {
					t.Fatal("stored foreground response did not bind the delivered mail")
				}
			}
			select {
			case <-h.llm.foreground:
				t.Fatal("already delivered input caused another model request")
			default:
			}
		})
	}
}

func TestAsyncCompactionReusesPendingCandidateAtWatermark(t *testing.T) {
	h := newAsyncHarness(t, "")
	run := h.run(t)
	next := h.startCandidate(t)
	second := asyncToolResponse("second")
	second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
	h.llm.responses <- second
	receiveSnapshotValue(t, h.secondTool)
	close(h.releaseSecond)

	// Only the model-request boundary can own this lock once the tool has
	// finished. Complete the producer while that boundary is waiting for it.
	deadline := time.Now().Add(5 * time.Second)
	for next.scope.mu.TryLock() {
		next.scope.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("foreground did not wait at the watermark")
		}
		time.Sleep(time.Millisecond)
	}
	h.completeCandidate(t, next.scope)
	resumed := receiveSnapshotValue(t, h.llm.foreground)
	if !strings.Contains(resumed.request.Messages[0].TextContent(), "CONTEXT CHECKPOINT") {
		t.Fatal("first resumed request did not use the candidate")
	}
	h.llm.responses <- asyncTextResponse("done", 500)
	if err := run.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.llm.background:
		t.Fatal("started a second summary generation")
	default:
	}
}

func TestAsyncCompactionRearmsAfterDurableCheckpoint(t *testing.T) {
	h := newAsyncHarness(t, "")
	run := h.run(t)
	next := h.startCandidate(t)
	first := next.scope.job
	h.completeCandidate(t, next.scope)
	h.llm.responses <- asyncToolResponse("second")
	receiveSnapshotValue(t, h.secondTool)
	close(h.releaseSecond)
	receiveSnapshotValue(t, h.llm.foreground)

	third := asyncToolResponse("third")
	args, err := json.Marshal(map[string]string{"detail": strings.Repeat("additional evidence ", 500)})
	if err != nil {
		t.Fatal(err)
	}
	third.response.Message.Parts = []model.Part{model.NewToolUsePart("third", "work", args)}
	third.response.Usage = model.Usage{Reported: true, PromptTokens: 3500, TotalTokens: 3500}
	h.llm.responses <- third
	window := receiveSnapshotValue(t, h.llm.foreground)
	background := receiveSnapshotValue(t, h.llm.background)
	second := window.scope.job
	if second == first || second.baseID != first.id || !reflect.DeepEqual(background.request.Messages[:len(background.request.Messages)-1], window.request.Messages) {
		t.Fatal("second candidate did not summarize the new window")
	}
	h.completeCandidate(t, window.scope)
	h.llm.responses <- asyncToolResponse("fourth")
	after := receiveSnapshotValue(t, h.llm.foreground).request
	if got := requestMessageTexts(after); len(got) < 2 || got[1] != "continue fixture" || strings.Contains(asyncMessagesText(after.Messages), "additional evidence") {
		t.Fatalf("incorrect second window: %v", got)
	}
	h.llm.responses <- asyncTextResponse("done", 500)
	if err := run.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}
	loaded := h.load(t)
	checkpoint, data, _ := compact.LatestCompactEvent(loaded.Events)
	if checkpoint == nil || checkpoint.ID != second.id || data.Revision != 2 || len(data.RetainedInputIDs) != 1 || h.effects.Load() != 4 {
		t.Fatalf("checkpoint=%+v effects=%d", data, h.effects.Load())
	}
}

func TestCompactionKeepsMailOutsideSampledRequest(t *testing.T) {
	scope := &session.EventScope{TurnID: "active"}
	mail := func(id string, seq uint64) *session.Event {
		proto := session.NewAgentCommunicationProtocol(session.ProtocolAgentCommunication{Text: "same result"})
		message := model.NewTextMessage(model.RoleUser, "same result")
		return &session.Event{ID: id, Seq: seq, Scope: scope, Type: session.EventTypeContext, Actor: session.ActorRef{Kind: session.ActorKindParticipant, ID: "green"}, Protocol: &proto, Message: &message}
	}
	first := mail("seen", 2)
	late := mail("arrived during sampling", 3)
	user := &session.Event{ID: "original", Seq: 1, Type: session.EventTypeUser, Scope: scope, Text: "publish the notes"}
	withdraw := &session.Event{ID: "revocation", Seq: 4, Type: session.EventTypeUser, Scope: scope, Text: "withdraw permission"}
	hash, err := requestmeta.Fingerprint([]*session.Event{user, first})
	if err != nil {
		t.Fatal(err)
	}
	reply := &session.Event{ID: "response", Seq: 5, Scope: scope, Type: session.EventTypeAssistant, Invocation: &session.EventInvocation{SampledThroughSeq: 2, SampledPrefixHash: hash}}
	history := []*session.Event{user, first, late, withdraw, reply}
	got := retainedCompactionInputs(history, scope.TurnID)
	if !reflect.DeepEqual(got, []*session.Event{user, late, withdraw}) {
		t.Fatalf("expected original, unsampled mail and revocation; got %v", got)
	}
	first.IdempotencyKey = "turn-input:active"
	hash, err = requestmeta.Fingerprint(history[:2])
	if err != nil {
		t.Fatal(err)
	}
	reply.Invocation.SampledPrefixHash = hash
	if got := retainedCompactionInputs(history, scope.TurnID); !reflect.DeepEqual(got, history[:4]) {
		t.Fatal("the initiating mail was dropped after sampling")
	}
	first.IdempotencyKey = ""
	for _, proof := range []*session.EventInvocation{nil, {SampledThroughSeq: 4, SampledPrefixHash: hash}} {
		reply.Invocation = proof
		if got := retainedCompactionInputs(history, scope.TurnID); !reflect.DeepEqual(got, history[:4]) {
			t.Fatal("missing or incompatible sampling evidence dropped mail")
		}
	}
}

func TestAsyncCompactionWatermarkWaitFallsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newAsyncHarness(t, "")
		run := h.run(t)
		next := h.startCandidate(t)
		job := next.scope.job
		second := asyncToolResponse("second")
		second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
		h.llm.responses <- second
		receiveSnapshotValue(t, h.secondTool)
		close(h.releaseSecond)
		// Advance virtual time past the 15s default hard-watermark wait cap while
		// the speculative generator remains blocked.
		time.Sleep(15 * time.Second)
		synctest.Wait()
		fallback := receiveSnapshotValue(t, h.llm.background)
		if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
			t.Fatal("expected foreground recovery")
		}
		receiveSnapshotValue(t, job.done)
		if !errors.Is(job.err, context.Canceled) {
			t.Fatalf("speculative generation ended with %v", job.err)
		}
		h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
		receiveSnapshotValue(t, h.llm.foreground)
		h.llm.responses <- asyncTextResponse("done", 500)
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, data, _ := compact.LatestCompactEvent(h.load(t).Events)
		if data.Revision != 1 || data.Trigger != "model_request_context_limit" {
			t.Fatalf("unexpected fallback checkpoint: %+v", data)
		}
	})
}
