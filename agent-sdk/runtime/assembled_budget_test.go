package runtime

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type assembledBudgetModel struct {
	*asyncProbeModel
	window int
}

func (m *assembledBudgetModel) ContextWindowTokens() int { return m.window }
func (*assembledBudgetModel) ProviderName() string       { return "openai-codex" }
func (*assembledBudgetModel) Name() string               { return "gpt-5.6-sol" }

func TestAssembledBudgetProtectsFreshInput(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		window, prefix, baseline int
	}{
		{"dynamic provider", 272000, 0, 270000},
		{"dynamic provider catalog", 258400, 0, 245000},
		{"assembled instructions", 272000, 247000, 0},
		{"assembled instructions catalog", 258400, 234000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			m := &assembledBudgetModel{h.llm, tc.window}
			cfg := CompactionConfig{Enabled: true}
			cfg.Async.Enabled = tc.baseline != 0
			rt, err := New(Config{Sessions: h.store, AgentFactory: chat.Factory{SystemPrompt: strings.Repeat("x", 4*tc.prefix)}, Compaction: cfg})
			if err != nil {
				t.Fatal(err)
			}
			spec := agent.AgentSpec{Model: m}
			if tc.baseline != 0 {
				_, err = h.store.AppendEvent(h.ctx, session.AppendEventRequest{SessionRef: h.active.SessionRef, MutationGuard: session.RuntimeMutationGuard(h.ctx), Event: providerUsageGateEvent(tc.baseline)})
				if err != nil {
					t.Fatal(err)
				}
				h.source.set(agent.ModelRequestSnapshot{Revision: "budget", Model: m})
				spec = agent.AgentSpec{ResolveModelRequest: h.source.resolve}
			}
			const input = "protected current question"
			run, err := rt.Run(h.ctx, agent.RunRequest{SessionRef: h.active.SessionRef, Input: input, AgentSpec: spec})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				run.Handle.Cancel()
				_ = run.Handle.WaitCompletion(t.Context())
				_ = run.Handle.Close()
			}()
			done := make(chan error, 1)
			go func() { done <- run.Handle.WaitCompletion(t.Context()) }()
			select {
			case err := <-done:
				t.Fatalf("ended before compaction: %v", err)
			case first := <-m.foreground:
				t.Fatalf("uncompacted foreground request with %d messages", len(first.request.Messages))
			case first := <-m.background:
				if text := asyncMessagesText(first.request.Messages); strings.Contains(text, input) || !strings.Contains(text, "synthetic history") {
					t.Fatal("wrong checkpoint source")
				}
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
			const steering = "new clarification"
			if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: steering}); err != nil {
				t.Fatal(err)
			}
			m.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			var next *model.Request
			select {
			case err := <-done:
				t.Fatalf("ended before dispatch: %v", err)
			case <-m.background:
				t.Fatal("retried the same history")
			case dispatched := <-m.foreground:
				next = dispatched.request
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
			loaded := h.load(t)
			checkpoint, data, ok := compact.LatestCompactEvent(loaded.Events)
			if !ok || data.Revision != 1 || data.TotalTokens < tc.prefix || data.TotalTokens >= tc.window || data.ContextWindowTokens != tc.window {
				t.Fatalf("invalid checkpoint budget %+v", data)
			}
			// Steering is taken from the queue only after checkpoint commit.
			if want := estimateModelRequestTokens(next) - estimateTextTokens(steering); data.TotalTokens != want {
				t.Fatalf("checkpoint estimate %d, want %d including protected input", data.TotalTokens, want)
			}
			for _, e := range loaded.Events {
				if e.Type == session.EventTypeUser && session.EventText(e) == input && e.Seq <= data.SummarizedThroughSeq {
					t.Fatal("checkpoint covered fresh input")
				}
			}
			if checkpoint == nil || !reflect.DeepEqual(requestMessageTexts(next), []string{compact.ModelSummaryText(session.EventText(checkpoint)), input, steering}) {
				t.Fatalf("unexpected resumed messages %v", messageLengths(next))
			}
			replay, err := chat.ProjectMessages(h.ctx, loaded.Session, compact.PromptEventsFromLatestCompact(mainInvocationEvents(loaded.Events)))
			if err != nil || !reflect.DeepEqual(replay, next.Messages) {
				t.Fatalf("model context differed on file replay: %v", err)
			}
			m.responses <- asyncTextResponse("ok", 100)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var totals []int
			for _, evt := range h.load(t).Events {
				if session.IsModelInvocationReceipt(evt) {
					totals = append(totals, usageFromAsyncReceipt(evt).TotalTokens)
				}
			}
			if !reflect.DeepEqual(totals, []int{2116, 116}) {
				t.Fatalf("provider settlement = %v", totals)
			}
		})
	}
}

func TestAssembledBudgetWithoutHistory(t *testing.T) {
	for _, tc := range []struct{ window, soft, effective int }{{272000, 248380, 261452}, {258400, 235864, 248277}} {
		for _, size := range []int{tc.soft - 1, tc.soft, tc.effective, tc.effective + 1} {
			store, active := newTestSessionService(t, "first-input")
			m := &assembledBudgetModel{newAsyncProbeModel(), tc.window}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}, Compaction: CompactionConfig{Enabled: true}})
			if err != nil {
				t.Fatal(err)
			}
			m.responses <- asyncTextResponse("ok", 100)
			run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: strings.Repeat("x", 4*size), AgentSpec: agent.AgentSpec{Model: m}})
			if err != nil {
				t.Fatal(err)
			}
			err = run.Handle.WaitCompletion(t.Context())
			_ = run.Handle.Close()
			assertAssembledAdmission(t, m, size, tc.effective, err)
		}
	}
}

// The history fits a normal chat request but cannot fit beside the summary
// instructions. A soft watermark alone must not prevent a valid dispatch.
func TestAssembledBudgetIndivisibleHistory(t *testing.T) {
	for _, tc := range []struct{ window, effective int }{{272000, 261452}, {258400, 248277}} {
		for _, extra := range []int{-40, 1, 1400} {
			h := newAsyncHarness(t, "")
			m := &assembledBudgetModel{h.llm, tc.window}
			history := estimatePromptEventsTokens(mainInvocationEvents(h.load(t).Events), m)
			const input = "next"
			fixed := tc.effective - history - 1 + extra
			rt, err := New(Config{Sessions: h.store, AgentFactory: chat.Factory{SystemPrompt: strings.Repeat("x", 4*fixed)}, Compaction: CompactionConfig{Enabled: true}})
			if err != nil {
				t.Fatal(err)
			}
			m.responses <- asyncTextResponse("ok", 100)
			m.summaries <- snapshotResponse{err: errors.New("unexpected oversized summary request")}
			run, err := rt.Run(h.ctx, agent.RunRequest{SessionRef: h.active.SessionRef, Input: input, AgentSpec: agent.AgentSpec{Model: m}})
			if err != nil {
				t.Fatal(err)
			}
			err = run.Handle.WaitCompletion(t.Context())
			_ = run.Handle.Close()
			assertAssembledAdmission(t, m, tc.effective+extra, tc.effective, err)
			if extra > 0 {
				assertCompactionTerminalReceipts(t, h.load(t).Events, 0)
			}
		}
	}
}

func TestAssembledBudgetCancelBeforeCommit(t *testing.T) {
	h := newAsyncHarness(t, "")
	m := &assembledBudgetModel{h.llm, 272000}
	m.ignoreStop = true
	m.cancelObserved = make(chan struct{})
	_, err := h.store.AppendEvent(h.ctx, session.AppendEventRequest{SessionRef: h.active.SessionRef, MutationGuard: session.RuntimeMutationGuard(h.ctx), Event: providerUsageGateEvent(270000)})
	if err != nil {
		t.Fatal(err)
	}
	h.source.set(agent.ModelRequestSnapshot{Revision: "cancel", Model: m})
	rt, err := New(Config{Sessions: h.store, AgentFactory: chat.Factory{}, Compaction: CompactionConfig{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	const question = "unsampled input survives cancellation"
	run, err := rt.Run(h.ctx, agent.RunRequest{SessionRef: h.active.SessionRef, Input: question, AgentSpec: agent.AgentSpec{ResolveModelRequest: h.source.resolve}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Handle.Close() }()
	receiveSnapshotValue(t, m.background)
	if err := run.Handle.Cancel().Err; err != nil {
		t.Fatal(err)
	}
	receiveSnapshotValue(t, m.cancelObserved)
	m.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
	if err := run.Handle.WaitCompletion(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel outcome = %v", err)
	}
	loaded := h.load(t)
	assertCompactionTerminalReceipts(t, loaded.Events, 1)
	users := 0
	for _, evt := range loaded.Events {
		if evt.Type == session.EventTypeUser && session.EventText(evt) == question {
			users++
		}
		if session.IsModelInvocationReceipt(evt) && usageFromAsyncReceipt(evt).TotalTokens != 2116 {
			t.Fatal("late provider settlement changed")
		}
	}
	if users != 1 || len(m.foreground) != 0 {
		t.Fatalf("users=%d, foreground=%d", users, len(m.foreground))
	}
}

func assertAssembledAdmission(t *testing.T, m *assembledBudgetModel, size, effective int, err error) {
	t.Helper()
	over := size > effective
	wantForeground := 1
	if over {
		wantForeground = 0
	}
	if (err != nil) != over || model.IsContextOverflow(err) != over || len(m.background) != 0 || len(m.foreground) != wantForeground {
		t.Fatalf("window=%d size=%d error=%v foreground=%d summaries=%d", m.window, size, err, len(m.foreground), len(m.background))
	}
}

func TestAssembledBudgetUsesResolvedPrefixAndProtectsOversizedInput(t *testing.T) {
	m := &assembledBudgetModel{newAsyncProbeModel(), 272000}
	rt, active := newGateDecisionRuntimeForTest(t, CompactionConfig{Enabled: true})
	large := strings.Repeat("x", 272000*4)
	appendTestEvent(t, rt.sessions, active.SessionRef, userTextEvent(large))
	req := &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, large)}}
	if _, err := rt.autoCompactDecisionBeforeModelRequest(t.Context(), active.SessionRef, m, req); !model.IsContextOverflow(err) {
		t.Fatalf("irreducible input: %v", err)
	}
	store, empty := newTestSessionService(t, "resolved-prefix")
	rt.sessions = store
	rt.compaction.EstimatedPromptPrefixTokens = 272000
	appendTestEvent(t, store, empty.SessionRef, userTextEvent("short input"))
	req.Messages = []model.Message{model.NewTextMessage(model.RoleUser, "short input")}
	if decision, err := rt.autoCompactDecisionBeforeModelRequest(t.Context(), empty.SessionRef, m, req); err != nil || decision.Reason != "" {
		t.Fatalf("static estimate blocked resolved request: %+v %v", decision, err)
	}
}
