package runtime

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
)

func TestAutoCompactModelWrapperPreservesWebSearcher(t *testing.T) {
	t.Parallel()

	runtime := forceGateRuntimeForWrapTest()
	wrapped := runtime.wrapModelForAutoCompaction(session.SessionRef{SessionID: "sess-web-search"}, searchCapableGateModel{}, nil)
	if _, ok := wrapped.(model.WebSearcher); !ok {
		t.Fatalf("wrapped model = %T, want WebSearcher capability", wrapped)
	}

	ctx, observation := toolbinding.Observe(t.Context())
	result, err := toolbinding.Call(ctx, web.NewSearch(), tool.Call{
		Input: json.RawMessage(`{"query":"latest release","max_results":1}`),
	}, toolbinding.Dispatch{Model: wrapped})
	if err != nil {
		t.Fatalf("web_search Call() error = %v", err)
	}
	payload := webSearchResultPayloadForTest(t, result)
	if got := payload["status"]; got != "completed" {
		t.Fatalf("status = %#v, want completed: %#v", got, payload)
	}
	if got := observation.BuiltinDisplay["provider"]; got != "test-search" {
		t.Fatalf("provider = %#v, want test-search", got)
	}
}

func TestAutoCompactModelWrapperDoesNotExposeWebSearcherForUnsupportedModel(t *testing.T) {
	t.Parallel()

	runtime := forceGateRuntimeForWrapTest()
	wrapped := runtime.wrapModelForAutoCompaction(session.SessionRef{SessionID: "sess-no-web-search"}, staticModel{text: "ok"}, nil)
	if _, ok := wrapped.(model.WebSearcher); ok {
		t.Fatalf("wrapped model = %T unexpectedly exposes WebSearcher", wrapped)
	}
}

func TestAutoCompactModelWrapperSkipsNonForceCompactor(t *testing.T) {
	t.Parallel()

	base := staticModel{text: "ok"}
	runtime := &Runtime{
		compaction: CompactionConfig{Enabled: true},
		compactor:  nonForceGateCompactor{},
	}
	wrapped := runtime.wrapModelForAutoCompaction(session.SessionRef{SessionID: "sess-non-force-gate"}, base, nil)
	if wrapped != base {
		t.Fatalf("wrapped model = %T, want original model when compactor cannot force", wrapped)
	}
}

func TestAutoCompactDecisionBeforeModelRequestUsesRequestEstimate(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		WatermarkRatio:             0.50,
		ForceWatermarkRatio:        0.80,
		DefaultContextWindowTokens: 256,
		ReserveOutputTokens:        8,
		SafetyMarginTokens:         4,
	})
	req := &model.Request{
		Messages: []model.Message{
			model.NewTextMessage(model.RoleUser, strings.Repeat("request-estimate ", 40)),
		},
	}

	decision, err := runtime.autoCompactDecisionBeforeModelRequest(context.Background(), activeSession.SessionRef, staticModel{text: "ok"}, req)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "model_request_context_watermark" {
		t.Fatalf("reason = %q, want model_request_context_watermark", decision.Reason)
	}
	if decision.Kind != compactionRecoveryKindWatermark {
		t.Fatalf("kind = %q, want %q", decision.Kind, compactionRecoveryKindWatermark)
	}
	if requestTokens := estimateModelRequestTokens(req); requestTokens == 0 || decision.Usage.TotalTokens < requestTokens {
		t.Fatalf("decision usage/request = %+v/%d, want request estimate included", decision.Usage, requestTokens)
	}
}

func TestAutoCompactDecisionBeforeModelRequestKeepsProviderUsageAuthoritativeForInlineImages(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})

	req := &model.Request{Messages: []model.Message{
		model.NewMessage(model.RoleUser,
			model.NewMediaPart(model.MediaModalityImage, model.MediaSource{
				Kind: model.MediaSourceInline,
				Data: strings.Repeat("A", 403992),
			}, "image/png", "first.png"),
			model.NewMediaPart(model.MediaModalityImage, model.MediaSource{
				Kind: model.MediaSourceInline,
				Data: strings.Repeat("B", 175800),
			}, "image/png", "second.png"),
			model.NewMediaPart(model.MediaModalityImage, model.MediaSource{
				Kind: model.MediaSourceInline,
				Data: strings.Repeat("C", 388608),
			}, "image/png", "third.png"),
		),
	}}
	providerEvent := providerUsageGateEvent(92576)
	setProviderEventPromptPrefix(providerEvent, req)
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, providerEvent)
	currentModel := matchingProviderGateModel()

	decision, err := runtime.autoCompactDecisionBeforeModelRequest(context.Background(), activeSession.SessionRef, currentModel, req)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "" {
		t.Fatalf("decision = %+v, want provider prompt usage below watermark to remain authoritative", decision)
	}

	view, ok, err := runtime.autoCompactModelRequestView(context.Background(), activeSession.SessionRef, currentModel, req)
	if err != nil {
		t.Fatalf("autoCompactModelRequestView() error = %v", err)
	}
	if !ok {
		t.Fatal("autoCompactModelRequestView() ok = false, want eligible post-progress request")
	}
	if view.usage.Source != compact.UsageSourceProvider {
		t.Fatalf("usage source = %q, want provider", view.usage.Source)
	}
	if view.usage.TotalTokens >= 100000 {
		t.Fatalf("provider usage total = %d, want production-shaped baseline below 100k", view.usage.TotalTokens)
	}
	if requestTokens := estimateModelRequestTokens(req); requestTokens >= 50000 {
		t.Fatalf("bounded three-image request estimate = %d, want below 50k", requestTokens)
	}
}

func TestAutoCompactDecisionBeforeModelRequestUsesChangedPrefixDelta(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})
	previousRequest := &model.Request{
		Instructions: []model.Part{model.NewTextPart("short system prompt")},
	}
	providerEvent := providerUsageGateEvent(210000)
	setProviderEventPromptPrefix(providerEvent, previousRequest)
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, providerEvent)
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, userTextEvent("fresh user prompt"))

	currentRequest := &model.Request{
		Instructions: []model.Part{
			model.NewTextPart(strings.Repeat("expanded runtime instruction ", 4000)),
		},
		Messages: []model.Message{
			model.NewMessage(model.RoleUser,
				model.NewMediaPart(model.MediaModalityImage, model.MediaSource{
					Kind: model.MediaSourceInline,
					Data: strings.Repeat("A", 1<<20),
				}, "image/png", "attachment.png"),
			),
		},
	}
	decision, err := runtime.autoCompactDecisionBeforeModelRequest(
		context.Background(),
		activeSession.SessionRef,
		matchingProviderGateModel(),
		currentRequest,
	)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "model_request_context_watermark" {
		t.Fatalf("decision = %+v, want changed prefix to trigger before first current-turn model progress", decision)
	}
	if decision.Usage.Source != compact.UsageSourceProvider {
		t.Fatalf("usage source = %q, want provider baseline reconciled with local prefix delta", decision.Usage.Source)
	}
	if decision.Usage.TotalTokens >= 250000 {
		t.Fatalf("usage total = %d, want prefix delta without attachment-size inflation", decision.Usage.TotalTokens)
	}
}

func TestAutoCompactDecisionBeforeModelRequestStillUsesProviderHighWater(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, providerUsageGateEvent(244000))

	decision, err := runtime.autoCompactDecisionBeforeModelRequest(
		context.Background(),
		activeSession.SessionRef,
		matchingProviderGateModel(),
		&model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "small delta")}},
	)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "model_request_context_limit" {
		t.Fatalf("reason = %q, want model_request_context_limit for provider high water", decision.Reason)
	}
	if decision.Usage.Source != compact.UsageSourceProvider || decision.Usage.TotalTokens < 244000 {
		t.Fatalf("usage = %+v, want provider high-water baseline", decision.Usage)
	}
}

func TestAutoCompactDecisionBeforeModelRequestAcceptsLegacyXAIResponseModel(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 500000,
	})
	providerEvent := providerUsageGateEvent(499550)
	providerEvent.Invocation.Provider = "xai"
	providerEvent.Invocation.Model = "grok-4.5-build"
	providerEvent.Invocation.ContextWindowTokens = 500000
	sdkMeta := nestedMap(providerEvent.Meta, "caelis", "sdk")
	sdkMeta["provider"] = "xai"
	sdkMeta["model"] = "grok-4.5-build"
	sdkMeta["context_window_tokens"] = 500000
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, providerEvent)

	currentModel := identifiedCompactionModel{
		staticModel:  staticModel{text: "ok"},
		providerName: "xai",
		modelName:    "grok-4.5",
	}
	decision, err := runtime.autoCompactDecisionBeforeModelRequest(
		context.Background(),
		activeSession.SessionRef,
		currentModel,
		&model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "small delta")}},
	)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "model_request_context_limit" {
		t.Fatalf("reason = %q, want legacy xAI usage to trigger model_request_context_limit", decision.Reason)
	}
	if decision.Usage.Source != compact.UsageSourceProvider || decision.Usage.TotalTokens < 499550 {
		t.Fatalf("usage = %+v, want legacy xAI provider high-water baseline", decision.Usage)
	}

	incompatible := providerTokenSnapshot{Provider: "xai", Model: "grok-4.20-build"}
	if providerSnapshotCompatibleWithIdentity(incompatible, "xai", "grok-4.5") {
		t.Fatal("grok-4.20-build must not match grok-4.5")
	}
}

func TestAutoCompactDecisionBeforeModelRequestProtectsFreshUserWithoutCurrentTurnProgress(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		WatermarkRatio:             0.10,
		ForceWatermarkRatio:        0.20,
		DefaultContextWindowTokens: 256,
		ReserveOutputTokens:        8,
		SafetyMarginTokens:         4,
	})
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, userTextEvent("fresh user prompt"))

	req := &model.Request{
		Messages: []model.Message{
			model.NewTextMessage(model.RoleUser, strings.Repeat("would-cross-watermark ", 80)),
		},
	}
	decision, err := runtime.autoCompactDecisionBeforeModelRequest(context.Background(), activeSession.SessionRef, staticModel{text: "ok"}, req)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason != "model_request_context_limit" || decision.historyCount != 2 ||
		strings.Contains(asyncMessagesText(decision.Request.Messages), "fresh user prompt") {
		t.Fatalf("did not isolate the old history: %+v", decision)
	}
}

func TestAutoCompactDecisionBeforeModelRequestAllowsProgressAfterLatestUser(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		WatermarkRatio:             0.10,
		ForceWatermarkRatio:        0.20,
		DefaultContextWindowTokens: 256,
		ReserveOutputTokens:        8,
		SafetyMarginTokens:         4,
	})
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, userTextEvent("fresh user prompt"))
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, assistantEvent("current turn progress"))

	req := &model.Request{
		Messages: []model.Message{
			model.NewTextMessage(model.RoleUser, strings.Repeat("cross-watermark ", 80)),
		},
	}
	decision, err := runtime.autoCompactDecisionBeforeModelRequest(context.Background(), activeSession.SessionRef, staticModel{text: "ok"}, req)
	if err != nil {
		t.Fatalf("autoCompactDecisionBeforeModelRequest() error = %v", err)
	}
	if decision.Reason == "" {
		t.Fatal("expected compaction decision after current-turn model progress")
	}
	if decision.Kind != compactionRecoveryKindWatermark {
		t.Fatalf("kind = %q, want %q", decision.Kind, compactionRecoveryKindWatermark)
	}
}

func TestAutoCompactDecisionAfterRetryExhaustedUsesEmergencyWatermark(t *testing.T) {
	t.Parallel()

	runtime, activeSession := newGateDecisionRuntimeForTest(t, CompactionConfig{
		Enabled:                    true,
		WatermarkRatio:             10.0,
		ForceWatermarkRatio:        10.0,
		DefaultContextWindowTokens: 256,
		ReserveOutputTokens:        8,
		SafetyMarginTokens:         4,
	})
	assistant := assistantEvent("provider high-water baseline")
	assistant.Invocation = &session.EventInvocation{
		Provider: "test-provider",
		Model:    "stub",
	}
	assistant.Meta = map[string]any{
		"prompt_tokens":     245,
		"completion_tokens": 1,
		"total_tokens":      246,
	}
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, userTextEvent("high water user"))
	appendTestEvent(t, runtime.sessions, activeSession.SessionRef, assistant)

	decision, compact, err := runtime.autoCompactDecisionAfterModelRequestFailure(
		context.Background(),
		activeSession.SessionRef,
		identifiedCompactionModel{
			staticModel:  staticModel{text: "ok"},
			providerName: "test-provider",
			modelName:    "stub",
		},
		&model.Request{},
		&model.RetryExhaustedError{MaxRetries: 5},
	)
	if err != nil {
		t.Fatalf("autoCompactDecisionAfterModelRequestFailure() error = %v", err)
	}
	if !compact {
		t.Fatal("expected retry-exhausted high-water decision to compact")
	}
	if decision.Reason != "model_request_retry_exhausted_high_water" {
		t.Fatalf("reason = %q, want model_request_retry_exhausted_high_water", decision.Reason)
	}
	if decision.Kind != compactionRecoveryKindRetryExhausted {
		t.Fatalf("kind = %q, want %q", decision.Kind, compactionRecoveryKindRetryExhausted)
	}
}

func forceGateRuntimeForWrapTest() *Runtime {
	cfg := normalizeCompactionConfig(CompactionConfig{Enabled: true})
	return &Runtime{
		compaction: cfg,
		compactor:  newCodexStyleCompactor(cfg),
	}
}

type nonForceGateCompactor struct{}

func (nonForceGateCompactor) Prepare(context.Context, compact.Request) (compact.Result, error) {
	return compact.Result{}, nil
}

func (nonForceGateCompactor) CompactOnOverflow(context.Context, compact.Request, error) (compact.Result, error) {
	return compact.Result{}, nil
}

type searchCapableGateModel struct{}

func (searchCapableGateModel) Name() string { return "search-capable-gate" }

func (searchCapableGateModel) ProviderName() string { return "test-search" }

func (searchCapableGateModel) Generate(context.Context, *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(func(*model.StreamEvent, error) bool) {}
}

func (searchCapableGateModel) SearchWeb(_ context.Context, req model.WebSearchRequest) (model.WebSearchResponse, error) {
	return model.WebSearchResponse{
		Query:    req.Query,
		Provider: "test-search",
		Model:    "search-capable-gate",
		Answer:   "answer",
		Results: []model.WebSearchResult{{
			Title: "Result",
			URL:   "https://example.com/result",
		}},
	}, nil
}

func webSearchResultPayloadForTest(t *testing.T, result tool.Result) map[string]any {
	t.Helper()
	raw, ok := result.Structured()
	if len(result.Content) != 1 || !ok {
		t.Fatalf("result content = %#v, want one JSON part", result.Content)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode result JSON: %v", err)
	}
	return payload
}

func newGateDecisionRuntimeForTest(t *testing.T, cfg CompactionConfig) (*Runtime, session.Session) {
	t.Helper()
	sessions, activeSession := newTestSessionService(t, "sess-gate-decision")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("initial user"))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("initial assistant"))
	return &Runtime{
		sessions:   sessions,
		compaction: normalizeCompactionConfig(cfg),
	}, activeSession
}

func providerUsageGateEvent(promptTokens int) *session.Event {
	event := assistantEvent("provider-measured progress")
	event.Invocation = &session.EventInvocation{
		Provider:            "openai-codex",
		Model:               "gpt-5.6-sol",
		ContextWindowTokens: 258400,
	}
	event.Meta = map[string]any{
		"caelis": map[string]any{
			"sdk": map[string]any{
				"provider":              "openai-codex",
				"model":                 "gpt-5.6-sol",
				"context_window_tokens": 258400,
				"usage": map[string]any{
					"provider":            "openai-codex",
					"prompt_tokens":       promptTokens,
					"cached_input_tokens": 0,
					"completion_tokens":   100,
					"total_tokens":        promptTokens + 100,
				},
			},
		},
	}
	return event
}

func setProviderEventPromptPrefix(event *session.Event, req *model.Request) {
	if event == nil {
		return
	}
	if event.Invocation == nil {
		event.Invocation = &session.EventInvocation{}
	}
	prefix := requestmeta.ForRequest(req)
	event.Invocation.PromptPrefixFingerprint = prefix.Fingerprint
	event.Invocation.PromptPrefixTokens = prefix.Tokens
}

func matchingProviderGateModel() identifiedCompactionModel {
	return identifiedCompactionModel{
		staticModel:  staticModel{text: "ok"},
		providerName: "openai-codex",
		modelName:    "gpt-5.6-sol",
	}
}
