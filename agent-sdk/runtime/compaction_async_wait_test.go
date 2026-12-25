package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestAsyncCompactionHardWatermarkWaitsBeyondOneSecondWithoutDuplicateGeneration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newAsyncHarness(t, "")
		h.rt.compaction.Async.GenerationTimeout = 30 * time.Second
		run := h.run(t)
		next := h.startCandidate(t)
		second := asyncToolResponse("second")
		second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
		h.llm.responses <- second
		receiveSnapshotValue(t, h.secondTool)
		close(h.releaseSecond)

		// Advance virtual time well past the legacy 1-second hard drop while the
		// speculative generation is still healthy and within GenerationTimeout.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		select {
		case dup := <-h.llm.background:
			t.Fatalf("discarded valid candidate after 1s and started duplicate compaction: %q", dup.request.Messages[len(dup.request.Messages)-1].TextContent())
		default:
		}
		select {
		case <-next.scope.job.done:
			t.Fatalf("valid candidate was prematurely canceled: %v", next.scope.job.err)
		default:
		}

		// Candidate finishes at 5s and must be adopted without synchronous fallback.
		h.completeCandidate(t, next.scope)
		resumed := receiveSnapshotValue(t, h.llm.foreground)
		if !strings.Contains(resumed.request.Messages[0].TextContent(), "CONTEXT CHECKPOINT") {
			t.Fatal("resumed request did not adopt waited candidate")
		}
		h.llm.responses <- asyncTextResponse("done", 500)
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-h.llm.background:
			t.Fatal("unexpected second compaction generation")
		default:
		}
		_, data, ok := compact.LatestCompactEvent(h.load(t).Events)
		if !ok || data.Trigger != "async_candidate" {
			t.Fatalf("checkpoint = %+v ok=%v, want async_candidate", data, ok)
		}
	})
}

type providerTimeoutLLM struct {
	*asyncProbeModel
	timeout time.Duration
}

func (m *providerTimeoutLLM) RequestTimeout() time.Duration { return m.timeout }
func (*providerTimeoutLLM) TracksInvocations()              {}
func (m *providerTimeoutLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return model.Generate(ctx, m.asyncProbeModel, req)
}

func TestAsyncCompactionWaitRespectsConfiguredAndProviderTimeoutThenFallsBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		generationTimeout time.Duration
		providerTimeout   time.Duration
		beforeExpiry      time.Duration
		afterExpiry       time.Duration
	}{
		{name: "generation_timeout", generationTimeout: 4 * time.Second, beforeExpiry: 3 * time.Second, afterExpiry: 2 * time.Second},
		{name: "provider_request_timeout", providerTimeout: 3 * time.Second, beforeExpiry: 2 * time.Second, afterExpiry: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newAsyncHarness(t, "")
				h.rt.compaction.Async.GenerationTimeout = tc.generationTimeout
				if tc.providerTimeout > 0 {
					wrapped := &providerTimeoutLLM{asyncProbeModel: h.llm, timeout: tc.providerTimeout}
					h.source.set(agent.ModelRequestSnapshot{Revision: "epoch-1", Model: wrapped, Tools: []tool.Tool{h.tool}})
				}
				run := h.run(t)
				next := h.startCandidate(t)
				job := next.scope.job
				second := asyncToolResponse("second")
				second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
				h.llm.responses <- second
				receiveSnapshotValue(t, h.secondTool)
				close(h.releaseSecond)

				// Before timeout: still waiting, no duplicate generation.
				time.Sleep(tc.beforeExpiry)
				synctest.Wait()
				select {
				case <-h.llm.background:
					t.Fatal("started fallback compaction before wait timeout elapsed")
				default:
				}

				// Past timeout: candidate is canceled and drained, then synchronous fallback runs.
				time.Sleep(tc.afterExpiry)
				synctest.Wait()
				receiveSnapshotValue(t, job.done)
				if !errors.Is(job.err, context.Canceled) && !errors.Is(job.err, context.DeadlineExceeded) {
					t.Fatalf("timed out candidate error = %v, want canceled or deadline exceeded", job.err)
				}
				fallback := receiveSnapshotValue(t, h.llm.background)
				if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
					t.Fatalf("expected synchronous fallback prompt, got %q", msgs[len(msgs)-1].TextContent())
				}
				h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
				receiveSnapshotValue(t, h.llm.foreground)
				h.llm.responses <- asyncTextResponse("done", 500)
				if err := run.Handle.WaitCompletion(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestAsyncCompactionCandidateFailureFallsBackImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newAsyncHarness(t, "")
		h.rt.compaction.Async.GenerationTimeout = 60 * time.Second
		run := h.run(t)
		_ = h.startCandidate(t)
		second := asyncToolResponse("second")
		second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
		h.llm.responses <- second
		receiveSnapshotValue(t, h.secondTool)
		close(h.releaseSecond)

		// Fail the background candidate while the foreground is waiting.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		h.llm.summaries <- snapshotResponse{err: errors.New("provider failure")}
		fallback := receiveSnapshotValue(t, h.llm.background)
		if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
			t.Fatalf("expected immediate synchronous fallback, got %q", msgs[len(msgs)-1].TextContent())
		}
		h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
		receiveSnapshotValue(t, h.llm.foreground)
		h.llm.responses <- asyncTextResponse("done", 500)
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAsyncCompactionWaitCancelableByStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newAsyncHarness(t, "")
		h.rt.compaction.Async.GenerationTimeout = 60 * time.Second
		run := h.run(t)
		next := h.startCandidate(t)
		job := next.scope.job
		second := asyncToolResponse("second")
		second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
		h.llm.responses <- second
		receiveSnapshotValue(t, h.secondTool)
		close(h.releaseSecond)

		time.Sleep(2 * time.Second)
		synctest.Wait()
		if err := run.Handle.Cancel().Err; err != nil {
			t.Fatal(err)
		}
		if err := run.Handle.WaitCompletion(t.Context()); !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitCompletion = %v, want context.Canceled", err)
		}
		select {
		case <-job.done:
		default:
			t.Fatal("background candidate was not drained on Stop")
		}
	})
}

func TestAsyncCompactionTurnEndReusesCompletedCandidateWithoutBlocking(t *testing.T) {
	t.Parallel()

	t.Run("adopts_completed_candidate_notifies_feed_and_strips_final_reasoning", func(t *testing.T) {
		t.Parallel()
		h := newAsyncHarness(t, "")
		var streamMu sync.Mutex
		var streamed []*session.Event
		run, err := h.rt.Run(h.ctx, agent.RunRequest{
			SessionRef: h.active.SessionRef,
			Input:      "continue fixture",
			SourceObserver: agent.SourceEventObserverFunc(func(_ context.Context, ev agent.SourceEvent) error {
				if ev.Canonical != nil {
					streamMu.Lock()
					streamed = append(streamed, session.CloneEvent(ev.Canonical))
					streamMu.Unlock()
				}
				return nil
			}),
			AgentSpec: agent.AgentSpec{ResolveModelRequest: h.source.resolve, ResolveSessionInstructions: h.instructions},
		})
		if err != nil {
			t.Fatal(err)
		}

		next := h.startCandidate(t)
		h.completeCandidate(t, next.scope)

		// Finish the Turn directly with a final answer that still carries stale
		// reasoning and an encrypted replay token from before compaction adoption.
		staleThinking := "stale turn-end thinking text"
		finalMsg := model.Message{
			Role: model.RoleAssistant,
			Parts: []model.Part{
				{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
					Visibility:  model.ReasoningVisibilityVisible,
					VisibleText: &staleThinking,
					Replay:      &model.ReplayMeta{Provider: "openai", Kind: "reasoning_encrypted_content", Token: "enc-stale-turn-end"},
				}},
				model.NewTextPart("final visible answer"),
			},
		}
		h.llm.responses <- snapshotResponse{response: &model.Response{
			Message: finalMsg, TurnComplete: true, StepComplete: true,
			Status: model.ResponseStatusCompleted, FinishReason: model.FinishReasonStop, FinishReasonReported: true,
			Usage: model.Usage{Reported: true, PromptTokens: 500, CompletionTokens: 16, TotalTokens: 516},
		}}
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}

		// 1. Feed/TUI stream received both final answer and compact completion notice.
		var sawFinal, sawCompact, sawNotice bool
		finalIdx, compactIdx := -1, -1
		streamMu.Lock()
		for i, ev := range streamed {
			if ev == nil {
				continue
			}
			if ev.Type == session.EventTypeAssistant && ev.Message != nil && ev.Message.TextContent() == "final visible answer" {
				sawFinal = true
				finalIdx = i
			}
			if compact.IsCompactEvent(ev) {
				sawCompact = true
				compactIdx = i
			}
			if ev.Type == session.EventTypeNotice && ev.Notice != nil && ev.Notice.Kind == session.EventNoticeKindCompact {
				sawNotice = true
			}
		}
		streamMu.Unlock()
		if !sawFinal || !sawCompact || !sawNotice || compactIdx <= finalIdx {
			t.Fatalf("feed events: final=%v(%d) compact=%v(%d) notice=%v", sawFinal, finalIdx, sawCompact, compactIdx, sawNotice)
		}

		// 2. Durable record preserves original final answer with its reasoning intact,
		// while the checkpoint follows it.
		loaded := h.load(t)
		checkpoint, data, ok := compact.LatestCompactEvent(loaded.Events)
		if !ok || data.Trigger != "async_candidate" {
			t.Fatalf("turn-end checkpoint = %+v ok=%v", data, ok)
		}
		var rawFinal *session.Event
		for _, ev := range loaded.Events {
			if ev.Type == session.EventTypeAssistant && ev.Message != nil && ev.Message.TextContent() == "final visible answer" {
				rawFinal = ev
			}
		}
		if rawFinal == nil || rawFinal.Seq >= checkpoint.Seq {
			t.Fatalf("raw final seq=%v checkpoint seq=%v", rawFinal, checkpoint.Seq)
		}
		if rawBytes, _ := json.Marshal(rawFinal); !strings.Contains(string(rawBytes), "enc-stale-turn-end") {
			t.Fatalf("original persisted final lost reasoning: %s", rawBytes)
		}

		// 3. Reopened Runtime reuses the turn-end checkpoint on the next Turn
		// and strips the stale reasoning from the pre-checkpoint final answer.
		resumed, err := New(Config{Sessions: h.store, AgentFactory: chat.Factory{}})
		if err != nil {
			t.Fatal(err)
		}
		turn2, err := resumed.Run(h.ctx, agent.RunRequest{
			SessionRef: h.active.SessionRef,
			Input:      "follow-up turn",
			AgentSpec:  agent.AgentSpec{ResolveModelRequest: h.source.resolve, ResolveSessionInstructions: h.instructions},
		})
		if err != nil {
			t.Fatal(err)
		}
		req2 := receiveSnapshotValue(t, h.llm.foreground).request
		req2JSON := asyncMessagesText(req2.Messages)
		if !strings.Contains(req2JSON, "CONTEXT CHECKPOINT") || !strings.Contains(req2JSON, "final visible answer") {
			t.Fatalf("turn 2 did not reuse turn-end checkpoint + final answer: %s", req2JSON)
		}
		if strings.Contains(req2JSON, "stale turn-end thinking text") || strings.Contains(req2JSON, "enc-stale-turn-end") {
			t.Fatalf("turn 2 leaked stale pre-checkpoint reasoning from turn-end final: %s", req2JSON)
		}
		h.llm.responses <- asyncTextResponse("turn 2 done", 400)
		if err := turn2.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancels_in_flight_candidate_at_turn_end_without_waiting", func(t *testing.T) {
		t.Parallel()
		h := newAsyncHarness(t, "")
		run := h.run(t)
		next := h.startCandidate(t)
		job := next.scope.job

		// Do not complete the candidate; finish the Turn immediately.
		h.llm.responses <- asyncTextResponse("finished while compact still running", 500)
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-job.done:
		default:
			t.Fatal("in-flight candidate was not drained at turn end")
		}
		if _, _, ok := compact.LatestCompactEvent(h.load(t).Events); ok {
			t.Fatal("in-flight candidate should not have been adopted at turn end")
		}
	})

	t.Run("skips_stale_authority_at_turn_end_without_failing_turn", func(t *testing.T) {
		t.Parallel()
		h := newAsyncHarness(t, "")
		var stale atomic.Bool
		h.source.set(agent.ModelRequestSnapshot{
			Revision: "epoch-1", Model: h.llm, Tools: []tool.Tool{h.tool},
			Validate: func(context.Context) (func(), error) {
				if stale.Load() {
					return nil, agent.ErrModelRequestSnapshotStale
				}
				return func() {}, nil
			},
		})
		run := h.run(t)
		next := h.startCandidate(t)
		h.completeCandidate(t, next.scope)
		stale.Store(true)
		h.llm.responses <- asyncTextResponse("finished after config rotated", 500)
		if err := run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatalf("stale turn-end authority failed completed Turn: %v", err)
		}
		if _, _, ok := compact.LatestCompactEvent(h.load(t).Events); ok {
			t.Fatal("stale authority must skip turn-end adoption")
		}
	})
}

func TestAsyncCompactionDiagnosticsClassifyOutcomesWithoutLeakingContent(t *testing.T) {
	t.Parallel()
	const (
		secretPrompt  = "SECRET_USER_PROMPT_9876"
		secretSummary = "SECRET_SUMMARY_BODY_5432"
		secretErr     = "SECRET_RAW_ERROR_1357"
	)

	var logMu sync.Mutex
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Scenario 1: skip (no_progress) + turn_end adoption.
	h1 := newAsyncHarness(t, "")
	h1.rt.diagnostics = logger
	run1, err := h1.rt.Run(h1.ctx, agent.RunRequest{
		SessionRef: h1.active.SessionRef,
		Input:      secretPrompt,
		AgentSpec:  agent.AgentSpec{ResolveModelRequest: h1.source.resolve, ResolveSessionInstructions: h1.instructions},
	})
	if err != nil {
		t.Fatal(err)
	}
	next1 := h1.startCandidate(t)
	h1.llm.summaries <- asyncTextResponse("CONTEXT CHECKPOINT\n"+secretSummary, 1800)
	receiveSnapshotValue(t, next1.scope.job.done)
	h1.llm.responses <- asyncTextResponse("ok", 500)
	if err := run1.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Scenario 2: candidate failure + fallback at hard watermark.
	h2 := newAsyncHarness(t, "")
	h2.rt.diagnostics = logger
	run2 := h2.run(t)
	next2 := h2.startCandidate(t)
	h2.llm.summaries <- snapshotResponse{err: errors.New(secretErr)}
	receiveSnapshotValue(t, next2.scope.job.done)
	second := asyncToolResponse("second")
	second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
	h2.llm.responses <- second
	receiveSnapshotValue(t, h2.secondTool)
	close(h2.releaseSecond)
	receiveSnapshotValue(t, h2.llm.background)
	h2.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 1800)
	receiveSnapshotValue(t, h2.llm.foreground)
	h2.llm.responses <- asyncTextResponse("done", 500)
	if err := run2.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}

	logMu.Lock()
	raw := logBuf.String()
	logMu.Unlock()

	for _, forbidden := range []string{secretPrompt, secretSummary, secretErr, h1.active.SessionID, h2.active.SessionID} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("diagnostics leaked forbidden value %q:\n%s", forbidden, raw)
		}
	}
	seenOutcomes := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid diagnostic JSON %q: %v", line, err)
		}
		if entry["component"] != "async_compaction" {
			continue
		}
		outcome, _ := entry["outcome"].(string)
		reason, _ := entry["reason"].(string)
		boundary, _ := entry["boundary"].(string)
		if outcome == "" || reason == "" || boundary == "" {
			t.Fatalf("incomplete diagnostic entry: %v", entry)
		}
		seenOutcomes[outcome] = true
	}
	for _, want := range []string{"adopted", "skipped", "fallback"} {
		if !seenOutcomes[want] {
			t.Fatalf("missing expected diagnostic outcome %q in %v\nlogs:\n%s", want, seenOutcomes, raw)
		}
	}
}

func TestAsyncCompactionOneShotTurnHasNoBackgroundOrIdleCost(t *testing.T) {
	t.Parallel()
	h := newAsyncHarness(t, "")
	run := h.run(t)
	receiveSnapshotValue(t, h.llm.foreground)
	h.llm.responses <- asyncTextResponse("one-shot answer", 500)
	if err := run.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-h.llm.background:
		t.Fatalf("one-shot turn unexpectedly launched background compaction: %+v", req)
	default:
	}
	if _, _, ok := compact.LatestCompactEvent(h.load(t).Events); ok {
		t.Fatal("one-shot turn unexpectedly wrote checkpoint")
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestAsyncCompactionWaitDefault15sCapIndependentFallbackAndRemainingDeadline(t *testing.T) {
	t.Parallel()

	t.Run("default_15s_cap_limits_long_generation_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.compaction.Async.GenerationTimeout = 60 * time.Second
			run := h.run(t)
			next := h.startCandidate(t)
			job := next.scope.job
			second := asyncToolResponse("second")
			second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
			h.llm.responses <- second
			receiveSnapshotValue(t, h.secondTool)
			close(h.releaseSecond)

			time.Sleep(14 * time.Second)
			synctest.Wait()
			select {
			case <-h.llm.background:
				t.Fatal("fell back before 15s default wait cap")
			default:
			}

			time.Sleep(2 * time.Second)
			synctest.Wait()
			receiveSnapshotValue(t, job.done)
			if !errors.Is(job.err, context.Canceled) {
				t.Fatalf("job.err = %v, want context.Canceled after 15s cap", job.err)
			}
			fallback := receiveSnapshotValue(t, h.llm.background)
			if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
				t.Fatalf("expected synchronous fallback prompt, got %q", msgs[len(msgs)-1].TextContent())
			}
			h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			receiveSnapshotValue(t, h.llm.foreground)
			h.llm.responses <- asyncTextResponse("done", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("short_fallback_timeout_does_not_truncate_wait_and_preserves_5s_reuse", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.compaction.Async.GenerationTimeout = 60 * time.Second
			h.rt.compaction.Async.FallbackTimeout = 2 * time.Second
			run := h.run(t)
			next := h.startCandidate(t)
			second := asyncToolResponse("second")
			second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
			h.llm.responses <- second
			receiveSnapshotValue(t, h.secondTool)
			close(h.releaseSecond)

			// 5s > FallbackTimeout(2s) but < default 15s cap: must still reuse candidate.
			time.Sleep(5 * time.Second)
			synctest.Wait()
			select {
			case <-h.llm.background:
				t.Fatal("FallbackTimeout prematurely truncated candidate wait")
			default:
			}
			h.completeCandidate(t, next.scope)
			resumed := receiveSnapshotValue(t, h.llm.foreground)
			if !strings.Contains(resumed.request.Messages[0].TextContent(), "CONTEXT CHECKPOINT") {
				t.Fatal("did not reuse 5s candidate when FallbackTimeout=2s")
			}
			h.llm.responses <- asyncTextResponse("done", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("respects_remaining_candidate_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.compaction.Async.GenerationTimeout = 10 * time.Second
			run := h.run(t)
			next := h.startCandidate(t)
			job := next.scope.job

			// Consume 7s of the 10s generation deadline before reaching the hard watermark.
			time.Sleep(7 * time.Second)
			synctest.Wait()

			second := asyncToolResponse("second")
			second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
			h.llm.responses <- second
			receiveSnapshotValue(t, h.secondTool)
			close(h.releaseSecond)

			// 2s later (9s total) still waiting; 2s after that (11s total > 10s deadline) must fall back.
			time.Sleep(2 * time.Second)
			synctest.Wait()
			select {
			case <-h.llm.background:
				t.Fatal("fell back before remaining deadline expired")
			default:
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			receiveSnapshotValue(t, job.done)
			fallback := receiveSnapshotValue(t, h.llm.background)
			if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
				t.Fatalf("expected synchronous fallback prompt, got %q", msgs[len(msgs)-1].TextContent())
			}
			h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			receiveSnapshotValue(t, h.llm.foreground)
			h.llm.responses <- asyncTextResponse("done", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("timeout_drains_noncooperative_producer_before_fallback", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.compaction.Async.GenerationTimeout = 4 * time.Second
			h.llm.ignoreStop = true
			h.llm.cancelObserved = make(chan struct{})
			run := h.run(t)
			next := h.startCandidate(t)
			job := next.scope.job

			second := asyncToolResponse("second")
			second.response.Usage = model.Usage{Reported: true, PromptTokens: 9600, TotalTokens: 9600}
			h.llm.responses <- second
			receiveSnapshotValue(t, h.secondTool)
			close(h.releaseSecond)

			// Wait timeout triggers cancellation, but fallback must NOT start until
			// the non-cooperative background producer and its receipt have drained.
			time.Sleep(5 * time.Second)
			synctest.Wait()
			receiveSnapshotValue(t, h.llm.cancelObserved)
			select {
			case <-h.llm.background:
				t.Fatal("synchronous fallback started before timed-out candidate drained")
			default:
			}

			// Let the cancelled producer finish and persist its usage receipt.
			h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			receiveSnapshotValue(t, job.done)
			fallback := receiveSnapshotValue(t, h.llm.background)
			if msgs := fallback.request.Messages; msgs[len(msgs)-1].TextContent() != syncCompactionPrompt {
				t.Fatalf("expected synchronous fallback after drain, got %q", msgs[len(msgs)-1].TextContent())
			}
			h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			receiveSnapshotValue(t, h.llm.foreground)
			h.llm.responses <- asyncTextResponse("done", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestAsyncCompactionAdoptionReleasesScopeLockDuringPersistenceAndCoordinatesDrain(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"boundary", "turn_end"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			h := newAsyncHarness(t, "")
			var releases atomic.Int64
			h.source.set(agent.ModelRequestSnapshot{
				Revision: "epoch-1", Model: h.llm, Tools: []tool.Tool{h.tool},
				Release: func() { releases.Add(1) },
			})

			entered := make(chan struct{})
			proceed := make(chan struct{})
			releaseWrite := sync.OnceFunc(func() { close(proceed) })
			defer releaseWrite()
			var lockFreeDuringPersist atomic.Bool
			var scopeRef atomic.Pointer[asyncCompactScope]
			h.store.beforeCheckpoint = func() {
				if s := scopeRef.Load(); s != nil && s.mu.TryLock() {
					lockFreeDuringPersist.Store(true)
					s.mu.Unlock()
				}
				close(entered)
				<-proceed
			}

			run := h.run(t)
			next := h.startCandidate(t)
			scopeRef.Store(next.scope)
			h.completeCandidate(t, next.scope)

			if path == "boundary" {
				h.llm.responses <- asyncToolResponse("second")
				receiveSnapshotValue(t, h.secondTool)
				close(h.releaseSecond)
			} else {
				h.llm.responses <- asyncTextResponse("final answer", 500)
			}

			receiveSnapshotValue(t, entered)
			if !lockFreeDuringPersist.Load() {
				releaseWrite()
				t.Fatalf("%s held scope.mu during durable checkpoint persistence", path)
			}

			// Concurrent duplicate adoption attempt must be a single-adoption no-op,
			// and concurrent drain must wait for in-flight persistence without releasing
			// the candidate authority prematurely.
			if err := next.scope.adoptCompletedAtTurnEnd(h.ctx, h.rt, h.active.SessionRef, nil); err != nil {
				releaseWrite()
				t.Fatalf("concurrent duplicate adopt returned error: %v", err)
			}
			releasesBeforeDrain := releases.Load()
			drainDone := make(chan error, 1)
			go func() {
				drainDone <- next.scope.drain(h.rt)
			}()
			select {
			case err := <-drainDone:
				releaseWrite()
				t.Fatalf("drain returned while lock-free persistence was still in progress: err=%v", err)
			case <-time.After(30 * time.Millisecond):
			}
			if releases.Load() != releasesBeforeDrain {
				releaseWrite()
				t.Fatalf("authority released while persistence was still in progress: before=%d now=%d", releasesBeforeDrain, releases.Load())
			}

			releaseWrite()
			if err := receiveSnapshotValue(t, drainDone); err != nil {
				t.Fatalf("concurrent drain error: %v", err)
			}

			if path == "boundary" {
				receiveSnapshotValue(t, h.llm.foreground)
				h.llm.responses <- asyncTextResponse("done", 500)
			}
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
			checkpoints := 0
			for _, ev := range h.load(t).Events {
				if compact.IsCompactEvent(ev) {
					checkpoints++
				}
			}
			if checkpoints != 1 {
				t.Fatalf("checkpoints = %d, want exactly 1", checkpoints)
			}
		})
	}
}

func TestAsyncCompactionDrainDoesNotMisreportCompletedFailureAsCancelled(t *testing.T) {
	t.Parallel()
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

	h := newAsyncHarness(t, "")
	h.rt.diagnostics = logger
	run := h.run(t)
	next := h.startCandidate(t)

	// Fail the background candidate before the Turn exits on a foreground error,
	// so scope.drain runs directly without adoptCompletedAtTurnEnd.
	h.llm.summaries <- snapshotResponse{err: errors.New("provider boom")}
	receiveSnapshotValue(t, next.scope.job.done)

	h.llm.responses <- snapshotResponse{err: errors.New("foreground terminal failure")}
	if err := run.Handle.WaitCompletion(t.Context()); err == nil {
		t.Fatal("expected foreground error")
	}

	logMu.Lock()
	raw := logBuf.String()
	logMu.Unlock()

	var sawSkippedFailure bool
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid diagnostic JSON %q: %v", line, err)
		}
		if entry["component"] != "async_compaction" {
			continue
		}
		if entry["outcome"] == "cancelled" {
			t.Fatalf("completed failure was misreported as cancelled: %v\nfull logs:\n%s", entry, raw)
		}
		if entry["outcome"] == "skipped" && entry["reason"] == "generation_failed" {
			sawSkippedFailure = true
		}
	}
	if !sawSkippedFailure {
		t.Fatalf("expected skipped/generation_failed diagnostic for completed failed candidate, got:\n%s", raw)
	}

	t.Run("unadopted_completed_candidate_is_skipped_not_cancelled", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var buf bytes.Buffer
		l := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &mu, buf: &buf}, &slog.HandlerOptions{Level: slog.LevelInfo}))
		h2 := newAsyncHarness(t, "")
		h2.rt.diagnostics = l
		run2 := h2.run(t)
		next2 := h2.startCandidate(t)
		h2.completeCandidate(t, next2.scope)

		// End Turn with foreground error so adoptCompletedAtTurnEnd is skipped
		// and drain handles the already-completed candidate.
		h2.llm.responses <- snapshotResponse{err: errors.New("foreground error after candidate finished")}
		if err := run2.Handle.WaitCompletion(t.Context()); err == nil {
			t.Fatal("expected foreground error")
		}
		mu.Lock()
		logs := buf.String()
		mu.Unlock()
		var sawUnadopted bool
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}
			if entry["component"] != "async_compaction" {
				continue
			}
			if entry["outcome"] == "cancelled" {
				t.Fatalf("completed unadopted candidate misreported as cancelled: %v", entry)
			}
			if entry["outcome"] == "skipped" && entry["reason"] == "turn_drain_unadopted" {
				sawUnadopted = true
			}
		}
		if !sawUnadopted {
			t.Fatalf("expected skipped/turn_drain_unadopted diagnostic, got:\n%s", logs)
		}
	})
}
