package runtime

import (
	"context"
	"errors"
	"iter"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
)

type overflowPrefixModel struct {
	requests  []*model.Request
	summary   string
	proactive bool
}

func (*overflowPrefixModel) ProviderName() string { return "fixture" }
func (*overflowPrefixModel) Name() string         { return "overflow-prefix-fixture" }

func (m *overflowPrefixModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.requests = append(m.requests, model.CloneRequest(req))
	return func(yield func(*model.StreamEvent, error) bool) {
		text := "resumed"
		switch {
		case !m.proactive && len(m.requests) == 1:
			yield(nil, &model.ContextOverflowError{Cause: errors.New("provider rejected original context")})
			return
		case isRuntimeCompactionRequest(req):
			text = m.summary
		}
		yield(model.StreamEventFromResponse(&model.Response{
			Message: model.NewTextMessage(model.RoleAssistant, text), TurnComplete: true,
		}), nil)
	}
}

func TestOverflowReassemblesAndCompactsAgainBeforeDispatch(t *testing.T) {
	t.Run("provider rejection", func(t *testing.T) { testMultiplePrefixes(t, false) })
	t.Run("assembled over budget", func(t *testing.T) { testMultiplePrefixes(t, true) })
}

func testMultiplePrefixes(t *testing.T, proactive bool) {
	store, active := newTestSessionService(t, "multi-prefix")
	var history []string
	// Keep the replayed tail above the foreground budget after the first
	// checkpoint, with room for edits to the compaction instructions.
	const historyRepeats = 1100
	for _, tag := range []string{"a", "b", "c", "d", "e"} {
		input := strings.Repeat(tag+" ", historyRepeats) + tag
		event := userTextEvent(input)
		if tag == "a" {
			// The original image would exhaust this prefix's budget. Both the
			// rejected request and the rebuilt prefix must use its placeholder.
			event.Message.Parts = append(event.Message.Parts, model.NewMediaPart(model.MediaModalityImage, model.MediaSource{Kind: model.MediaSourceInline, Data: runtimeViewImagePNG}, "image/png", "pixel.png"))
			input += "\n[Historical image omitted: the current model does not support image input.]"
		}
		if tag == "e" && !proactive {
			// Only a provider-calibrated estimate permits the initial dispatch.
			event = assistantEvent(input)
			event.Invocation = &session.EventInvocation{Provider: "fixture", Model: "overflow-prefix-fixture"}
			event.Meta = map[string]any{"caelis": map[string]any{"sdk": map[string]any{"usage": map[string]any{"prompt_tokens": 100}}}}
		}
		history = append(history, input)
		appendTestEvent(t, store, active.SessionRef, event)
	}
	llm := &overflowPrefixModel{proactive: proactive, summary: "Keep the approved task, original receipts, and pending verification."}
	size := estimateMessageTokens(model.NewTextMessage(model.RoleUser, history[0]))
	budget := estimateTextTokens(syncCompactionPrompt) + 5*size/2
	rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}, Compaction: CompactionConfig{
		Enabled: true, DefaultContextWindowTokens: budget + 32, ReserveOutputTokens: 16, SafetyMarginTokens: 16,
		WatermarkRatio: 1, ForceWatermarkRatio: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	const input = "Keep this current input exactly."
	run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: input, AgentSpec: agent.AgentSpec{
		ResolveModelRequest: func(context.Context) (agent.ModelRequestSnapshot, error) {
			return agent.ModelRequestSnapshot{Model: llm, Validate: func(context.Context) (func(), error) {
				return func() {}, nil
			}}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}
	requests := llm.requests
	if !proactive {
		if len(requests) != 4 || requests[0].Messages[0].TextContent() != history[0] || isRuntimeCompactionRequest(requests[0]) {
			t.Fatal("expected provider rejection after historical media projection")
		}
		requests = requests[1:]
	}
	if len(requests) != 3 {
		t.Fatalf("requests after admission = %d, want two summaries and one resumed dispatch", len(requests))
	}
	first, second, resumed := requests[0], requests[1], requests[2]
	if want := []string{history[0], history[1], syncCompactionPrompt}; !reflect.DeepEqual(requestMessageTexts(first), want) {
		t.Fatalf("first prefix message lengths = %v, want the maximum two complete original messages", messageLengths(first))
	}
	checkpoint := compact.ModelSummaryText(normalizeCompactMarkdown(llm.summary))
	if want := []string{checkpoint, history[2], history[3], syncCompactionPrompt}; !reflect.DeepEqual(requestMessageTexts(second), want) {
		t.Fatalf("second prefix message lengths = %v, want first checkpoint and next two original messages", messageLengths(second))
	}
	if want := []string{checkpoint, history[4], input}; !reflect.DeepEqual(requestMessageTexts(resumed), want) || resumed.DisableTools {
		t.Fatalf("resumed message lengths = %v, want checkpoint, uncovered original tail and current input", messageLengths(resumed))
	}
	loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	var ends []uint64
	for _, event := range loaded.Events {
		if data, ok := session.CheckpointDataFromEvent(event); ok {
			ends = append(ends, data.SummarizedThroughSeq)
		}
	}
	if len(ends) != 2 || ends[0] == 0 || ends[1] != ends[0]+2 {
		t.Fatalf("durable checkpoint coverage = %v", ends)
	}
}

func messageLengths(req *model.Request) []int {
	result := make([]int, 0, len(req.Messages))
	for _, msg := range req.Messages {
		result = append(result, len(msg.TextContent()))
	}
	return result
}

func TestOverflowKeepsIndivisibleHistoryWithoutWritingCheckpoint(t *testing.T) {
	for _, tt := range []struct {
		name      string
		history   string
		summary   string
		wantCalls int
	}{
		{"oversized_first_message", strings.Repeat("one indivisible message ", 1000), "", 0},
		{"no_token_progress", strings.Repeat("older ", 50), strings.Repeat("a larger checkpoint output ", 200), 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, active := newTestSessionService(t, tt.name)
			appendTestEvent(t, store, active.SessionRef, userTextEvent(tt.history))
			llm := &overflowPrefixModel{summary: tt.summary}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}, Compaction: CompactionConfig{
				Enabled: true, DefaultContextWindowTokens: 1600, ReserveOutputTokens: 16, SafetyMarginTokens: 16,
			}})
			if err != nil {
				t.Fatal(err)
			}
			run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: "exact current input", AgentSpec: agent.AgentSpec{
				ResolveModelRequest: func(context.Context) (agent.ModelRequestSnapshot, error) {
					return agent.ModelRequestSnapshot{Model: llm, Validate: func(context.Context) (func(), error) { return func() {}, nil }}, nil
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := run.Handle.WaitCompletion(t.Context()); !model.IsContextOverflow(err) {
				t.Fatalf("error = %v, want explicit context overflow", err)
			}
			loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, exists := compact.LatestCompactEvent(loaded.Events); exists || len(llm.requests) != tt.wantCalls {
				t.Fatalf("checkpoint=%t requests=%d, want uncovered history and %d requests", exists, len(llm.requests), tt.wantCalls)
			}
			got := eventTextsForTest(compact.PromptEventsFromLatestCompact(loaded.Events))
			if !reflect.DeepEqual(got, []string{strings.TrimSpace(tt.history), "exact current input"}) {
				t.Fatalf("original history was changed")
			}
		})
	}
}

func TestManualCompactionAcrossProcessRestart(t *testing.T) {
	const storeEnv = "CAELIS_TEST_COMPACTION_RESTART_STORE"
	if dir := os.Getenv(storeEnv); dir != "" {
		runManualCompactionRestartFixture(t, dir, os.Getenv("CAELIS_TEST_COMPACTION_RESTART_STAGE"))
		return
	}
	dir := t.TempDir()
	for _, stage := range []string{"seed", "reopen"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestManualCompactionAcrossProcessRestart$")
		cmd.Env = append(os.Environ(), storeEnv+"="+dir, "CAELIS_TEST_COMPACTION_RESTART_STAGE="+stage)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s subprocess: %v\n%s", stage, err, out)
		}
	}
}

func runManualCompactionRestartFixture(t *testing.T, dir, stage string) {
	const history = "Keep the admitted command's original receipt R-17 and unknown outcome."
	const summary = "Receipt R-17 remains unresolved. Observe it before continuing the approved task."
	ctx := t.Context()
	ref := session.SessionRef{AppName: "compaction", UserID: "owner", WorkspaceKey: "workspace", SessionID: "restart"}
	store := newLogicalFileStore(t, sessionfile.Config{RootDir: dir, SessionIDGenerator: func() string { return ref.SessionID }})
	rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{SystemPrompt: "fixture instructions"}})
	if err != nil {
		t.Fatal(err)
	}
	llm := &contextProbeModel{t: t, compactBody: summary, replyText: "fixture answer",
		wantCompactionInputContains: []string{history, "fixture answer"},
	}
	run := func(input string) {
		result, err := rt.Run(ctx, agent.RunRequest{SessionRef: ref, Input: input, AgentSpec: agent.AgentSpec{Model: llm}})
		if err != nil {
			t.Fatal(err)
		}
		if err := result.Handle.WaitCompletion(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if stage == "seed" {
		active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: ref.AppName, UserID: ref.UserID, Workspace: session.WorkspaceRef{Key: ref.WorkspaceKey, CWD: dir}})
		if err != nil {
			t.Fatal(err)
		}
		ref = active.SessionRef
		run(history)
		if llm.normalCalls != 1 || llm.compactionCalls != 0 {
			t.Fatalf("seed: normal=%d compact=%d", llm.normalCalls, llm.compactionCalls)
		}
		return
	}
	if stage != "reopen" {
		t.Fatalf("unknown stage %q", stage)
	}
	out, err := rt.Compact(ctx, CompactRequest{SessionRef: ref, Model: llm})
	if err != nil || !out.Compacted {
		t.Fatalf("cold Compact: compacted=%t error=%v", out.Compacted, err)
	}
	if data, ok := session.CheckpointDataFromEvent(out.Event); !ok || data.Generator != "model_context" || data.SourceEventCount != 2 {
		t.Fatalf("cold checkpoint coverage=%+v", data)
	}
	llm.wantMessageContains = []string{summary, "resume fixture"}
	llm.wantMessagesOmit = []string{history}
	run("resume fixture")
	if llm.normalCalls != 1 || llm.compactionCalls != 1 {
		t.Fatalf("reopen: normal=%d compact=%d", llm.normalCalls, llm.compactionCalls)
	}
}
