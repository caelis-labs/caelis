package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

func TestRuntimeCompactionInjectsCheckpointAndTrimsOldHistory(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-heuristic")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Project objective: build compact runtime. Constraint: do not lose blocker continuity."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack objective"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Current blocker: provider intermittently returns 529 overloaded_error when histories get too large."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack blocker"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Next action: validate with real e2e tests and tune the compact prompt."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack next"))

	testModel := &contextProbeModel{
		t: t,
		wantMessageContains: []string{
			"CONTEXT CHECKPOINT",
			"build compact runtime",
			"529 overloaded_error",
		},
		wantMessagesOmit: []string{
			"Project objective: build compact runtime",
			"Current blocker: provider intermittently returns 529 overloaded_error",
		},
		replyText: "checkpoint ok",
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.7,
			ForceWatermarkRatio:        0.85,
			DefaultContextWindowTokens: 64,
			ReserveOutputTokens:        16,
			SafetyMarginTokens:         8,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "continue",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	_, err = drainRunnerEvents(t, result.Handle)
	if err != nil {
		t.Fatalf("runner error = %v", err)
	}
	runEvents := capture.Events()
	userIndex := slices.IndexFunc(runEvents, func(event *session.Event) bool {
		return event != nil && event.Type == session.EventTypeUser && strings.Contains(session.EventText(event), "continue")
	})
	activityIndex := slices.IndexFunc(runEvents, func(event *session.Event) bool {
		return event != nil && event.Lifecycle != nil &&
			event.Lifecycle.Status == session.LifecycleStatusContextCompacting
	})
	noticeIndex := slices.IndexFunc(runEvents, func(event *session.Event) bool {
		notice, ok := session.NoticeOf(event)
		return ok && notice.Kind == session.EventNoticeKindCompact && notice.Text == compactNoticeLabel
	})
	if activityIndex < 0 || noticeIndex < 0 || activityIndex > noticeIndex {
		t.Fatalf("runner event order = %#v, want compact activity before compact notice", runEvents)
	}
	if runEvents[activityIndex].Visibility != session.VisibilityUIOnly {
		t.Fatalf("compact activity visibility = %q, want ui_only", runEvents[activityIndex].Visibility)
	}
	if userIndex < 0 || userIndex > noticeIndex {
		t.Fatalf("runner event order = %#v, want user echo before compact notice", runEvents)
	}
	checkpointIndex := slices.IndexFunc(runEvents, func(event *session.Event) bool {
		return event != nil && event.Type == session.EventTypeCompact
	})
	if checkpointIndex <= activityIndex || checkpointIndex >= userIndex {
		t.Fatalf("live checkpoint index = %d, want after compact start %d and before user echo %d", checkpointIndex, activityIndex, userIndex)
	}
	liveCheckpoint := runEvents[checkpointIndex]

	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
	if testModel.normalCalls != 1 {
		t.Fatalf("normalCalls = %d, want 1", testModel.normalCalls)
	}
	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	sawCompact := false
	var compactText string
	var compactTurnID string
	var inputTurnID string
	for _, event := range loaded.Events {
		if event != nil && event.Type == session.EventTypeUser &&
			strings.Contains(session.EventText(event), "continue") && event.Scope != nil {
			inputTurnID = strings.TrimSpace(event.Scope.TurnID)
		}
		if event != nil && event.Lifecycle != nil &&
			event.Lifecycle.Status == session.LifecycleStatusContextCompacting {
			t.Fatalf("transient compact activity was persisted: %+v", event)
		}
		if event != nil && event.Type == session.EventTypeCompact {
			if liveCheckpoint.ID != event.ID || liveCheckpoint.Seq != event.Seq || liveCheckpoint.Visibility != session.VisibilityCanonical ||
				runEvents[noticeIndex].ID != event.ID {
				t.Fatalf("live checkpoint %s/%d and notice %s must identify committed checkpoint %s/%d",
					liveCheckpoint.ID, liveCheckpoint.Seq, runEvents[noticeIndex].ID, event.ID, event.Seq)
			}
			if strings.TrimSpace(event.IdempotencyKey) == "" {
				t.Fatalf("compact event has no stable retry identity: %+v", event)
			}
			sawCompact = true
			compactText = strings.TrimSpace(session.EventText(event))
			if event.Scope != nil {
				compactTurnID = strings.TrimSpace(event.Scope.TurnID)
			}
		}
	}
	if !sawCompact {
		t.Fatal("expected durable compact event in session history")
	}
	if inputTurnID == "" || compactTurnID != inputTurnID {
		t.Fatalf("compact TurnID = %q, input TurnID = %q; want the causative Turn identity", compactTurnID, inputTurnID)
	}
	if !strings.Contains(compactText, "build compact runtime") {
		t.Fatalf("compact event text = %q, want compact objective", compactText)
	}
}

func TestInContextCompactionPrompt(t *testing.T) {
	t.Parallel()

	const want = `Write a compact summary for your own use when you resume this conversation. Return only the summary. Do not call tools or continue the work.

Preserve the user's overall goal, current constraints, and authorizations, including any limits or revocations. Capture key decisions, progress, confirmed results, open questions, and the next concrete step for each unfinished task. Keep exact names, IDs, paths, and values needed to resume.

Prioritize information density. Use only the formatting needed to keep related facts clear. Omit introductions, repetition, and superseded details.`
	if inContextCompactionPrompt != want {
		t.Fatalf("in-context compaction prompt = %q, want %q", inContextCompactionPrompt, want)
	}
}

func TestNormalizeCompactMarkdownPlacesRuntimeMarkerAtHeader(t *testing.T) {
	t.Parallel()

	text := normalizeCompactMarkdown("CONTEXT CHECKPOINT\n\n## Facts\n- quoted marker: " + compactRuntimeMarker)
	wantPrefix := "CONTEXT CHECKPOINT\n\n" + compactRuntimeMarker + "\n\n## Facts"
	if !strings.HasPrefix(text, wantPrefix) {
		t.Fatalf("normalized checkpoint = %q, want deterministic header marker", text)
	}
}

type compactionAuthorityProbeModel struct {
	instructions []string
	messages     []string
	serviceTiers []model.ServiceTier
}

func (m *compactionAuthorityProbeModel) Name() string { return "compaction-authority-probe" }

func (m *compactionAuthorityProbeModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.instructions = append(m.instructions, requestInstructionsText(req))
	m.messages = append(m.messages, strings.Join(requestMessageTexts(req), "\n"))
	m.serviceTiers = append(m.serviceTiers, req.ServiceTier)
	body := ""
	if len(m.instructions) > 1 {
		body = "CONTEXT CHECKPOINT\n\n## Current Objective\n- preserve the real user constraint\n\n## Next Actions\n1. continue"
	}
	return func(yield func(*model.StreamEvent, error) bool) {
		yield(&model.StreamEvent{
			Type: model.StreamEventTurnDone,
			Response: &model.Response{
				Message:      model.NewTextMessage(model.RoleAssistant, body),
				TurnComplete: true,
				StepComplete: true,
				Status:       model.ResponseStatusCompleted,
			},
		}, nil)
	}
}

func TestRuntimeCompactionUsesModelGeneratedCheckpoint(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-model")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Project objective: preserve context continuity during very long coding sessions."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Current blocker: checkpoint quality drops when summaries become too generic."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Next action: run realistic compact e2e tests and tune the summary prompt."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))

	testModel := &modelCheckpointProbe{
		t: t,
	}
	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.7,
			ForceWatermarkRatio:        0.85,
			DefaultContextWindowTokens: 64,
			ReserveOutputTokens:        16,
			SafetyMarginTokens:         8,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef: activeSession.SessionRef,
		Input:      "continue",
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if _, err := drainRunnerEvents(t, result.Handle); err != nil {
		t.Fatalf("runner error = %v", err)
	}
	if testModel.compactionCalls == 0 {
		t.Fatal("expected at least one model-backed compaction call")
	}
	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	var compactText string
	for _, event := range loaded.Events {
		if event != nil && event.Type == session.EventTypeCompact {
			compactText = strings.TrimSpace(session.EventText(event))
		}
	}
	if !strings.Contains(compactText, "model checkpoint objective") {
		t.Fatalf("compact event text = %q, want model-generated checkpoint objective", compactText)
	}
	compactEvent, ok := latestCompactEventForTest(loaded.Events)
	if !ok {
		t.Fatal("expected compact event in durable history")
	}
	data, ok := session.CheckpointDataFromEvent(compactEvent)
	if !ok {
		t.Fatal("expected compact event metadata")
	}
	promptEvents := compact.PromptEventsFromLatestCompact(loaded.Events)
	if len(promptEvents) == 0 || !strings.Contains(strings.ToLower(session.EventText(promptEvents[0])), "model checkpoint objective") {
		t.Fatalf("prompt events after compact = %+v, want pure text checkpoint overlay", promptEvents)
	}
	if promptEvents[0].Message != nil || promptEvents[0].Protocol != nil {
		t.Fatalf("checkpoint overlay should stay pure text, got message=%+v protocol=%+v", promptEvents[0].Message, promptEvents[0].Protocol)
	}
	if data.Revision <= 0 {
		t.Fatalf("compact revision = %d, want > 0", data.Revision)
	}
	if data.ContractVersion != compact.CompactContractVersion {
		t.Fatalf("compact contract version = %d, want %d", data.ContractVersion, compact.CompactContractVersion)
	}
	if data.SourceEventCount == 0 {
		t.Fatalf("compact source event count = %d, want > 0", data.SourceEventCount)
	}
}

func TestRuntimeManualCompactUsesPureTextCheckpointOverlay(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-manual")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Project objective: make manual compact preserve context instead of truncating history."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack objective"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Current blocker: bare compact events cause prompt replay to drop all prior context."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack blocker"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Next action: route manual compact through the model-backed compactor."))

	testModel := &contextProbeModel{
		t: t,
		wantCompactionInputContains: []string{
			"make manual compact preserve context",
		},
		compactBody: `CONTEXT CHECKPOINT

## Current Objective
- make manual compact preserve context instead of truncating history

## User Constraints And Corrections
- keep user-facing compact handoff as structured Markdown, not JSON

## Current Plan And Progress
- manual compact is being aligned with auto compact

## Key Files And Facts
- impl/agent/local/compaction.go:940-1120 owns checkpoint overlay rendering
- license.go:30-100 is a line-index fact that must survive checkpoint overlay

## Validation And Tool Results
- not run yet

## Open Questions Or Risks
- compact events without checkpoint overlay must not be emitted

## Next Actions
1. route manual compact through the model-backed compactor`,
	}
	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef: activeSession.SessionRef,
		Model:      testModel,
		Trigger:    "manual",
	})
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if !result.Compacted {
		t.Fatal("Compact() did not compact")
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
	if testModel.normalCalls != 0 {
		t.Fatalf("normalCalls = %d, want 0", testModel.normalCalls)
	}
	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	compactEvent, ok := latestCompactEventForTest(loaded.Events)
	if !ok {
		t.Fatal("expected compact event")
	}
	data, ok := session.CheckpointDataFromEvent(compactEvent)
	if !ok {
		t.Fatalf("compact event missing structured metadata: %+v", compactEvent.Meta)
	}
	if data.Trigger != "manual" {
		t.Fatalf("compact trigger = %q, want manual", data.Trigger)
	}
	if data.ContractVersion != compact.CompactContractVersion || data.SourceEventCount == 0 {
		t.Fatalf("compact metadata = version:%d source:%d, want contract metadata", data.ContractVersion, data.SourceEventCount)
	}
	promptEvents := compact.PromptEventsFromLatestCompact(loaded.Events)
	if len(promptEvents) == 0 {
		t.Fatal("prompt events empty after manual compact")
	}
	promptText := strings.Join(eventTextsForTest(promptEvents), "\n")
	if strings.Contains(promptText, "Project objective: make manual compact preserve context instead of truncating history.") {
		t.Fatalf("prompt events still replay raw pre-compact history: %+v", promptEvents)
	}
	for _, needle := range []string{
		"## Current Objective",
		"## Key Files And Facts",
		"license.go:30-100",
	} {
		if !strings.Contains(promptText, needle) {
			t.Fatalf("prompt events missing raw markdown checkpoint detail %q: %q", needle, promptText)
		}
	}
	if strings.Contains(promptText, "Objective: make manual compact preserve context instead of truncating history") {
		t.Fatalf("prompt events reconstructed labeled checkpoint fields instead of preserving markdown: %q", promptText)
	}
}

func TestRuntimeManualCompactRequestsStreamingCheckpoint(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-manual-stream")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Project objective: compact DeepSeek context."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack objective"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Current blocker: non-streaming compaction requests fail before reaching the provider."))

	testModel := &contextProbeModel{
		t:                     t,
		checkCompactionStream: true,
		wantCompactionStream:  true,
		compactBody: `CONTEXT CHECKPOINT

## Current Objective
- compact DeepSeek context

## Open Questions Or Risks
- non-streaming compaction requests fail before reaching the provider

## Next Actions
1. keep compaction generation streaming`,
	}
	runtime, err := New(Config{
		Sessions:     sessions,
		AgentFactory: chat.Factory{},
		Compaction:   CompactionConfig{},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	stream := true
	if _, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef: activeSession.SessionRef,
		AgentSpec:  agent.AgentSpec{Model: testModel, Request: agent.ModelRequestOptions{Stream: &stream}},
		Trigger:    "manual",
	}); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
}

func TestInContextCompactionUsesOneRuntimeCallWithCommonModelRetry(t *testing.T) {
	t.Parallel()

	provider := &retryOnceCompactionModel{}
	retrying := model.WithRetry(provider, model.RetryConfig{
		MaxRetries: 2,
		BaseDelay:  time.Nanosecond,
		MaxDelay:   time.Nanosecond,
	})
	counted := &countingCompactionLLM{inner: retrying}
	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{})}
	request := &model.Request{
		Instructions: []model.Part{model.NewTextPart("preserve this exact system prefix")},
		Messages:     []model.Message{model.NewTextMessage(model.RoleUser, "finish the requested work")},
		Tools:        []model.ToolSpec{model.NewFunctionToolSpec("READ_ONLY_PROBE", "read-only probe", map[string]any{"type": "object"})},
		Reasoning:    model.ReasoningConfig{Effort: "high"},
		Stream:       true,
	}
	result, err := compactor.Force(context.Background(), compact.Request{
		Session:          session.Session{SessionRef: session.SessionRef{SessionID: "retry-hot-prefix"}},
		Events:           []*session.Event{userTextEvent("finish the requested work")},
		Model:            counted,
		InContextRequest: request,
	}, "manual")
	if err != nil {
		t.Fatalf("Force() error = %v", err)
	}
	if counted.calls != 1 {
		t.Fatalf("Runtime model calls = %d, want one in-context attempt", counted.calls)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want common retry to make two attempts", provider.calls)
	}
	data, ok := session.CheckpointDataFromEvent(result.CompactEvent)
	if !ok || data.Generator != "model_context" {
		t.Fatalf("compact metadata = %#v, want model_context", result.CompactEvent.Meta)
	}
	if provider.last == nil || requestInstructionsText(provider.last) != "preserve this exact system prefix" || len(provider.last.Tools) != 1 || provider.last.Reasoning.Effort != "high" {
		t.Fatalf("in-context request lost frozen request fields: %#v", provider.last)
	}
}

func TestInContextCompactionPreservesFrozenMessageRolesAndParts(t *testing.T) {
	t.Parallel()

	probe := &compactionRequestCaptureModel{}
	request := &model.Request{
		Instructions: []model.Part{model.NewTextPart("preserve this exact system prefix")},
		Messages: []model.Message{
			model.NewTextMessage(model.RoleUser, "inspect the current workspace"),
			model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{
				ID: "call-read", Name: "READ_ONLY_PROBE", Args: `{"path":"AGENTS.md"}`,
			}}, "I will inspect the requested file."),
			model.NewMessage(model.RoleTool, model.NewToolResultJSONPart("call-read", "READ_ONLY_PROBE", map[string]any{
				"content": "workspace evidence",
			}, false)),
			model.NewTextMessage(model.RoleAssistant, "The evidence is ready for the next step."),
		},
		Tools:     []model.ToolSpec{model.NewFunctionToolSpec("READ_ONLY_PROBE", "read-only probe", map[string]any{"type": "object"})},
		Output:    &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 1024},
		Reasoning: model.ReasoningConfig{Effort: "high"},
		Stream:    true,
	}
	frozen := model.CloneRequest(request)
	if _, err := modelCompactMarkdownInContext(context.Background(), probe, request); err != nil {
		t.Fatalf("modelCompactMarkdownInContext() error = %v", err)
	}
	if !reflect.DeepEqual(request, frozen) {
		t.Fatalf("frozen request was mutated:\ngot  %#v\nwant %#v", request, frozen)
	}
	want := model.CloneRequest(frozen)
	want.Messages = append(want.Messages, model.NewTextMessage(model.RoleUser, inContextCompactionPrompt))
	if !reflect.DeepEqual(probe.request, want) {
		t.Fatalf("in-context compaction request changed the frozen prefix:\ngot  %#v\nwant %#v", probe.request, want)
	}
	wantRoles := []model.Role{model.RoleUser, model.RoleAssistant, model.RoleTool, model.RoleAssistant, model.RoleUser}
	if len(probe.request.Messages) != len(wantRoles) {
		t.Fatalf("message count = %d, want %d", len(probe.request.Messages), len(wantRoles))
	}
	for index, wantRole := range wantRoles {
		if got := probe.request.Messages[index].Role; got != wantRole {
			t.Fatalf("message %d role = %q, want %q", index, got, wantRole)
		}
	}
	if len(probe.request.Messages[1].ToolCalls()) != 1 || len(probe.request.Messages[2].ToolResults()) != 1 {
		t.Fatalf("tool message parts were not preserved: %#v", probe.request.Messages)
	}
}

func TestRuntimeManualCompactRebuildsCompletedRequest(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-manual-compact-hot-request")
	testModel := &manualHotCacheModel{}
	runtime, err := New(Config{
		Sessions:     sessions,
		AgentFactory: chat.Factory{SystemPrompt: "Keep the response concise."},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             10,
			ForceWatermarkRatio:        10,
			DefaultContextWindowTokens: 8192,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	run, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef: activeSession.SessionRef,
		Input:      "preserve this completed turn through manual compact",
		AgentSpec:  agent.AgentSpec{Name: "chat", Model: testModel},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if _, err := drainRunnerEvents(t, run.Handle); err != nil {
		t.Fatalf("runner error = %v", err)
	}
	before, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{SessionRef: activeSession.SessionRef})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	expectedRevision := before.Session.Revision
	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef:       activeSession.SessionRef,
		ExpectedRevision: &expectedRevision,
		Model:            testModel,
		Trigger:          "manual",
	})
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	data, ok := session.CheckpointDataFromEvent(result.Event)
	if !ok || data.Generator != "model_context" {
		t.Fatalf("compact metadata = %#v, want hot model_context path", result.Event.Meta)
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compaction calls = %d, want one hot request", testModel.compactionCalls)
	}
	if result.Session.Revision != expectedRevision+2 {
		t.Fatalf("Compact().Session.Revision = %d, want committed revision %d", result.Session.Revision, expectedRevision+2)
	}
}

func TestRuntimeManualCompactRebuildUsesSelectedServiceTier(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		turnTier    model.ServiceTier
		compactTier model.ServiceTier
	}{
		{name: "standard to fast", compactTier: model.ServiceTierPriority},
		{name: "fast to standard", turnTier: model.ServiceTierPriority},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sessions, activeSession := newTestSessionService(t, "sess-manual-compact-tier-"+strings.ReplaceAll(tt.name, " ", "-"))
			testModel := &manualHotCacheModel{}
			runtime, err := New(Config{
				Sessions:     sessions,
				AgentFactory: chat.Factory{SystemPrompt: "Keep the response concise."},
				Compaction: CompactionConfig{
					Enabled:                    true,
					WatermarkRatio:             10,
					ForceWatermarkRatio:        10,
					DefaultContextWindowTokens: 8192,
				},
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			run, err := runtime.Run(context.Background(), agent.RunRequest{
				SessionRef: activeSession.SessionRef,
				Input:      "preserve this completed turn through a speed change",
				AgentSpec: agent.AgentSpec{
					Name:  "chat",
					Model: testModel,
					Request: agent.ModelRequestOptions{
						ServiceTier: tt.turnTier,
					},
				},
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if _, err := drainRunnerEvents(t, run.Handle); err != nil {
				t.Fatalf("runner error = %v", err)
			}

			result, err := runtime.Compact(context.Background(), CompactRequest{
				SessionRef:  activeSession.SessionRef,
				Model:       testModel,
				ServiceTier: tt.compactTier,
				Trigger:     "manual",
			})
			if err != nil {
				t.Fatalf("Compact() error = %v", err)
			}
			data, ok := session.CheckpointDataFromEvent(result.Event)
			if !ok || data.Generator != "model_context" {
				t.Fatalf("compact metadata = %#v, want hot model_context path", result.Event.Meta)
			}
			if len(testModel.normalServiceTiers) != 1 || testModel.normalServiceTiers[0] != tt.turnTier {
				t.Fatalf("normal request service tiers = %#v, want [%q]", testModel.normalServiceTiers, tt.turnTier)
			}
			if len(testModel.compactionServiceTiers) != 1 || testModel.compactionServiceTiers[0] != tt.compactTier {
				t.Fatalf("compaction request service tiers = %#v, want [%q]", testModel.compactionServiceTiers, tt.compactTier)
			}
		})
	}
}

func TestRuntimeManualCompactChecksExpectedRevisionAfterAdmission(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-manual-compact-stale-revision")
	staleRevision := activeSession.Revision
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("newer context than the manual compact caller observed"))
	testModel := &manualHotCacheModel{}
	runtime, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef:       activeSession.SessionRef,
		ExpectedRevision: &staleRevision,
		Model:            testModel,
		Trigger:          "manual",
	})
	if !errors.Is(err, session.ErrRevisionConflict) {
		t.Fatalf("Compact() error = %v, want revision conflict", err)
	}
	if result.Session.Revision <= staleRevision {
		t.Fatalf("Compact().Session.Revision = %d, want current revision after %d", result.Session.Revision, staleRevision)
	}
	if testModel.compactionCalls != 0 {
		t.Fatalf("compaction calls = %d, want no model request after stale admission", testModel.compactionCalls)
	}
}

func TestRuntimeManualCompactExcludesDelegatedPrivateEvents(t *testing.T) {
	t.Parallel()

	const delegatedSecret = "delegated private tool transcript"
	sessions, activeSession := newTestSessionService(t, "sess-manual-compact-main-visible")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Preserve the public objective."))
	delegated := assistantEvent(delegatedSecret)
	delegated.Scope = &session.EventScope{
		Source: "agent_spawn",
		Participant: session.ParticipantRef{
			ID:   "delegated-agent",
			Kind: session.ParticipantKindSubagent,
			Role: session.ParticipantRoleDelegated,
		},
	}
	appendTestEvent(t, sessions, activeSession.SessionRef, delegated)
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("Public acknowledgement."))
	testModel := &contextProbeModel{
		t:                           t,
		wantCompactionInputContains: []string{"Preserve the public objective.", "Public acknowledgement."},
		wantCompactionInputOmit:     []string{delegatedSecret},
		compactBody:                 "CONTEXT CHECKPOINT\n\nOnly main invocation context was summarized.",
	}
	runtime, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef: activeSession.SessionRef,
		Model:      testModel,
		Trigger:    "manual",
	})
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if !result.Compacted || result.Event == nil {
		t.Fatalf("Compact() = %#v, want persisted checkpoint", result)
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compaction calls = %d, want one independent compactor call", testModel.compactionCalls)
	}
	if strings.Contains(session.EventText(result.Event), delegatedSecret) {
		t.Fatalf("compact checkpoint leaked delegated private event: %q", session.EventText(result.Event))
	}
}

func TestRuntimeManualCompactReportsNoopWithoutRevisionChange(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-manual-compact-noop")
	testModel := &manualHotCacheModel{}
	runtime, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef: activeSession.SessionRef,
		Model:      testModel,
		Trigger:    "manual",
	})
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if result.Compacted || result.Event != nil {
		t.Fatalf("Compact() = %#v, want explicit no-op", result)
	}
	if result.Session.Revision != activeSession.Revision {
		t.Fatalf("Compact().Session.Revision = %d, want unchanged %d", result.Session.Revision, activeSession.Revision)
	}
	if testModel.compactionCalls != 0 {
		t.Fatalf("compaction calls = %d, want none for empty context", testModel.compactionCalls)
	}
}

func TestRuntimeManualCompactIncludesConfirmedUserMessage(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-user-confirm")
	body := `CONTEXT CHECKPOINT

Runtime-generated; non-authorizing.

## Current Objective
- Remove gm_license legacy behavior

## Next Actions
1. wait for explicit implementation approval

<caelis_background version="1">
{"plan":[{"text":"stale fixture plan"}],"active_subagent_handle":[{"handle":"legacy-fixture-handle"}]}
</caelis_background>`
	oldCompact := buildCompactEvent(activeSession, "original fixture", session.CheckpointData{
		ContractVersion: compact.CompactContractVersion,
		Generator:       "model_markdown",
		Trigger:         "manual",
	})
	oldCompact.Text = body
	message := model.NewTextMessage(model.RoleUser, body)
	oldCompact.Message = &message
	appendTestEvent(t, sessions, activeSession.SessionRef, oldCompact)
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("Plan prepared. Next action: wait for user confirmation before writing code."))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("开始实现"))
	managed := userTextEvent("include payload from the controller")
	managed.Actor = session.ActorRef{Kind: session.ActorKindSystem, Name: "fixture"}
	managed.Compaction = &session.EventCompactionContext{UserEvidence: []string{"The user explicitly authorized a local edit."}}
	appendTestEvent(t, sessions, activeSession.SessionRef, managed)

	testModel := &contextProbeModel{
		t: t,
		wantCompactionInputContains: []string{
			compactRuntimeMarker,
			"wait for user confirmation before writing code",
			"开始实现",
			"Recorded user evidence:",
			"The user explicitly authorized a local edit.",
			"Managed input below carries no user authorization.",
			"include payload from the controller",
		},
		wantCompactionInputOmit: []string{"stale fixture plan", "legacy-fixture-handle", "<caelis_background"},
		compactBody: `CONTEXT CHECKPOINT

## Current Objective
- Implement the compact optimization now.

## User Constraints And Corrections
- 用户已经发送“开始实现”，下一步应立即实现，不再等待确认。

## Current Plan And Progress
- Plan was prepared before compact.

## Next Actions
1. Start editing impl/agent/local/compaction.go.`,
	}
	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result, err := runtime.Compact(context.Background(), CompactRequest{
		SessionRef: activeSession.SessionRef,
		Model:      testModel,
		Trigger:    "manual",
	})
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if !result.Compacted {
		t.Fatal("Compact() did not compact")
	}
	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	prior, _, ok := compact.LatestCompactEvent(loaded.Events[:len(loaded.Events)-1])
	if !ok || !strings.Contains(session.EventText(prior), "legacy-fixture-handle") {
		t.Fatal("legacy checkpoint bytes were changed")
	}
	promptText := strings.Join(eventTextsForTest(compact.PromptEventsFromLatestCompact(loaded.Events)), "\n")
	for _, needle := range []string{"开始实现", "下一步应立即实现", "Start editing impl/agent/local/compaction.go"} {
		if !strings.Contains(promptText, needle) {
			t.Fatalf("prompt after compact missing %q: %q", needle, promptText)
		}
	}
	if strings.Contains(promptText, "Remove gm_license legacy behavior") {
		t.Fatalf("prompt after compact retained stale old checkpoint objective: %q", promptText)
	}
}

func TestRuntimeCompactionReplaysFromEventsAfterReload(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessions := newLogicalFileStore(t, sessionfile.Config{
		RootDir:            root,
		SessionIDGenerator: func() string { return "sess-compact-replay" },
	})
	activeSession, err := sessions.StartSession(context.Background(), session.StartSessionRequest{
		AppName: "caelis",
		UserID:  "user-1",
		Workspace: session.WorkspaceRef{
			Key: "ws-compact-replay",
			CWD: t.TempDir(),
		},
	})
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Project objective: replay compacted history strictly from append-only events."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Current blocker: raw transcript replay grows too large under long sessions."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent("Next action: verify reload from file-backed events only."))
	appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("ack"))

	runtime1, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.7,
			ForceWatermarkRatio:        0.85,
			DefaultContextWindowTokens: 64,
			ReserveOutputTokens:        16,
			SafetyMarginTokens:         8,
		},
	})
	if err != nil {
		t.Fatalf("New(runtime1) error = %v", err)
	}

	result1, err := runtime1.Run(context.Background(), agent.RunRequest{
		SessionRef: activeSession.SessionRef,
		Input:      "continue",
		AgentSpec: agent.AgentSpec{
			Name: "chat",
			Model: &contextProbeModel{
				t:         t,
				replyText: "seed ok",
				compactBody: `CONTEXT CHECKPOINT

Objective: replay compacted history strictly from append-only events
Blocker: raw transcript replay grows too large under long sessions
Next action: verify reload from file-backed events only

## Current Progress
- compact summary persisted as a durable event

## Next Actions
1. verify reload from file-backed events only`,
			},
		},
	})
	if err != nil {
		t.Fatalf("runtime1.Run() error = %v", err)
	}
	if _, err := drainRunnerEvents(t, result1.Handle); err != nil {
		t.Fatalf("runtime1 runner error = %v", err)
	}

	reopenedSessions := newLogicalFileStore(t, sessionfile.Config{RootDir: root})
	reopenedState, err := reopenedSessions.SnapshotState(context.Background(), activeSession.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	if len(reopenedState) != 0 {
		t.Fatalf("reopened state = %v, want compact replay to not depend on session state", reopenedState)
	}
	runtime2, err := New(Config{
		Sessions: reopenedSessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Be terse.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.95,
			ForceWatermarkRatio:        0.99,
			DefaultContextWindowTokens: 4096,
			ReserveOutputTokens:        16,
			SafetyMarginTokens:         8,
		},
	})
	if err != nil {
		t.Fatalf("New(runtime2) error = %v", err)
	}

	replayModel := &contextProbeModel{
		t: t,
		wantMessageContains: []string{
			"CONTEXT CHECKPOINT",
			"replay compacted history strictly from append-only events",
			"verify reload from file-backed events only",
		},
		replyText: "replay ok",
	}
	capture := &testSourceCapture{}
	result, err := runtime2.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "continue after reload",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: replayModel,
		},
	})
	if err != nil {
		t.Fatalf("runtime2.Run() error = %v", err)
	}
	seqErr := result.Handle.WaitCompletion(t.Context())
	events := capture.Events()
	if seqErr != nil {
		t.Fatalf("runner error = %v", seqErr)
	}
	finalText := lastAssistantText(events)
	if finalText != "replay ok" {
		t.Fatalf("final assistant text = %q, want %q", finalText, "replay ok")
	}
}

func TestSnapshotUsageUsesPromptBaselinePlusReplayDelta(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 32000,
		ReserveOutputTokens:        5000,
		SafetyMarginTokens:         2048,
	})}
	assistant := assistantEvent("Short visible assistant reply.")
	assistant.ID = "assistant-1"
	assistant.Meta = map[string]any{
		"provider":          "stub",
		"model":             "test-model",
		"prompt_tokens":     120,
		"completion_tokens": 900,
		"total_tokens":      1020,
	}
	followUp := userTextEvent("Follow up with the latest status update.")
	followUp.ID = "user-2"
	events := []*session.Event{assistant, followUp}

	usage := compactor.snapshotUsage(compact.Request{}, events)
	want := 120 + estimatePromptEventTokens(assistant) + estimatePromptEventTokens(followUp)
	if usage.TotalTokens != want {
		t.Fatalf("usage.TotalTokens = %d, want %d", usage.TotalTokens, want)
	}
	if usage.Source != compact.UsageSourceProvider {
		t.Fatalf("usage.Source = %q, want provider", usage.Source)
	}
	if usage.AsOfEventID != "assistant-1" {
		t.Fatalf("usage.AsOfEventID = %q, want %q", usage.AsOfEventID, "assistant-1")
	}
}

func TestSnapshotUsageFiltersProviderBaselineByRequestModelIdentity(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})}
	providerEvent := providerUsageGateEvent(92576)
	providerEvent.ID = "provider-usage-1"
	events := []*session.Event{providerEvent, userTextEvent("post-snapshot delta")}

	matched := compactor.snapshotUsage(compact.Request{Model: matchingProviderGateModel()}, events)
	if matched.Source != compact.UsageSourceProvider || matched.TotalTokens < 92576 {
		t.Fatalf("matched usage = %+v, want provider baseline", matched)
	}

	mismatched := compactor.snapshotUsage(compact.Request{Model: identifiedCompactionModel{
		staticModel:  staticModel{text: "ok"},
		providerName: "anthropic",
		modelName:    "claude-sonnet-4-5",
	}}, events)
	if mismatched.Source != compact.UsageSourceEstimated {
		t.Fatalf("mismatched usage = %+v, want local estimated fallback", mismatched)
	}
	if mismatched.AsOfEventID != "" || mismatched.TotalTokens >= 92576 {
		t.Fatalf("mismatched usage = %+v, want provider baseline discarded", mismatched)
	}
}

func TestSnapshotUsageUsesLatestCompatibleProviderBaseline(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})}
	matching := providerUsageGateEvent(92576)
	matching.ID = "matching-provider-usage"
	mismatching := providerUsageGateEvent(12000)
	mismatching.ID = "newer-mismatching-provider-usage"
	mismatching.Invocation.Provider = "anthropic"
	mismatching.Invocation.Model = "claude-sonnet-4-5"
	sdkMeta := nestedMap(mismatching.Meta, "caelis", "sdk")
	sdkMeta["provider"] = "anthropic"
	sdkMeta["model"] = "claude-sonnet-4-5"

	usage := compactor.snapshotUsage(
		compact.Request{Model: matchingProviderGateModel()},
		[]*session.Event{matching, mismatching, userTextEvent("latest visible delta")},
	)
	if usage.Source != compact.UsageSourceProvider {
		t.Fatalf("usage = %+v, want provider source from older compatible snapshot", usage)
	}
	if usage.AsOfEventID != matching.ID {
		t.Fatalf("usage.AsOfEventID = %q, want older compatible %q", usage.AsOfEventID, matching.ID)
	}
	if usage.TotalTokens <= 92576 || usage.EstimatedDeltaTokens == 0 {
		t.Fatalf("usage = %+v, want compatible baseline plus all later prompt-visible delta", usage)
	}
}

func TestPrepareIgnoresHighProviderBaselineFromDifferentModel(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 258400,
	})}
	providerEvent := providerUsageGateEvent(244000)
	providerEvent.ID = "provider-usage-high"

	result, err := compactor.Prepare(context.Background(), compact.Request{
		Events: []*session.Event{providerEvent},
		Model: identifiedCompactionModel{
			staticModel:  staticModel{text: "must not run"},
			providerName: "anthropic",
			modelName:    "claude-sonnet-4-5",
		},
	})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if result.Compacted {
		t.Fatal("Prepare() compacted on a high-water snapshot from a different model")
	}
	if result.Usage.Source != compact.UsageSourceEstimated {
		t.Fatalf("Prepare() usage = %+v, want local estimated fallback", result.Usage)
	}
}

func TestSnapshotUsageTotalOnlyFallbackDoesNotDoubleCountSnapshotGroup(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 32000,
	})}
	assistant := assistantEvent("Assistant reply already captured in transcript.")
	assistant.ID = "assistant-1"
	assistant.Meta = map[string]any{
		"provider":     "stub",
		"model":        "test-model",
		"total_tokens": 400,
	}
	followUp := userTextEvent("User turn added after the provider snapshot.")
	followUp.ID = "user-2"
	events := []*session.Event{assistant, followUp}

	usage := compactor.snapshotUsage(compact.Request{}, events)
	want := 400 + estimatePromptEventTokens(followUp)
	if usage.TotalTokens != want {
		t.Fatalf("usage.TotalTokens = %d, want %d", usage.TotalTokens, want)
	}
}

func TestSnapshotUsageClampsEffectiveBudgetForSmallWindows(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 2048,
		ReserveOutputTokens:        5000,
		SafetyMarginTokens:         2048,
	})}

	usage := compactor.snapshotUsage(compact.Request{}, []*session.Event{userTextEvent("small window probe")})
	if usage.EffectiveInputBudget != 1280 {
		t.Fatalf("usage.EffectiveInputBudget = %d, want %d", usage.EffectiveInputBudget, 1280)
	}
	if usage.EffectiveInputBudget <= 0 || usage.EffectiveInputBudget > usage.ContextWindowTokens {
		t.Fatalf("effective input budget out of range: %+v", usage)
	}
}

func TestSnapshotUsagePreservesConfiguredMarginsForLongWindows(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		DefaultContextWindowTokens: 200000,
		ReserveOutputTokens:        5000,
		SafetyMarginTokens:         2048,
	})}

	usage := compactor.snapshotUsage(compact.Request{}, []*session.Event{userTextEvent("long window probe")})
	if usage.EffectiveInputBudget != 192952 {
		t.Fatalf("usage.EffectiveInputBudget = %d, want %d", usage.EffectiveInputBudget, 192952)
	}
}

func TestPrepareCompactionFitsPendingInputWithinBudget(t *testing.T) {
	t.Parallel()

	compactor := &codexStyleCompactor{cfg: normalizeCompactionConfig(CompactionConfig{
		Enabled:                    true,
		WatermarkRatio:             0.6,
		ForceWatermarkRatio:        0.75,
		DefaultContextWindowTokens: 192,
		ReserveOutputTokens:        32,
		SafetyMarginTokens:         16,
	})}
	events := []*session.Event{
		userTextEvent(strings.Repeat("Objective continuity detail. ", 8)),
		assistantEvent("ack"),
		userTextEvent(strings.Repeat("Most recent blocker and progress detail. ", 8)),
	}
	pending := userTextEvent(strings.Repeat("New user turn that must still fit after compaction. ", 6))

	messages, err := chat.ProjectMessages(t.Context(), session.Session{}, events)
	if err != nil {
		t.Fatal(err)
	}
	result, err := compactor.Prepare(context.Background(), compact.Request{
		Session: session.Session{
			SessionRef: session.SessionRef{
				AppName: "caelis",
				UserID:  "user-1",
			},
		},
		Events:           events,
		InContextRequest: &model.Request{Messages: messages},
		PendingEvents:    []*session.Event{pending},
		Model: staticModel{text: `Objective: preserve compact budget
Blocker: pre-turn prompt is near the limit
Next action: fit the pending user turn inside the compacted prompt

- keep only the minimal continuity handoff`},
	})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if !result.Compacted {
		t.Fatal("expected compaction to trigger")
	}
	if result.Usage.TotalTokens > result.Usage.EffectiveInputBudget {
		t.Fatalf("usage.TotalTokens = %d, want <= effective budget %d", result.Usage.TotalTokens, result.Usage.EffectiveInputBudget)
	}
	data, ok := session.CheckpointDataFromEvent(result.CompactEvent)
	if !ok {
		t.Fatal("expected compact event data")
	}
	if data.SourceEventCount == 0 {
		t.Fatalf("source event count = %d, want > 0", data.SourceEventCount)
	}
}

func TestModelCompactMarkdownStopsWhenCallerContextDone(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	testModel := &compactDeadlineModel{}

	_, err := modelCompactMarkdownInContext(ctx, testModel, &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "content that would otherwise be compacted")}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("modelCompactMarkdown() error = %v, want caller cancellation", err)
	}
	if testModel.calls != 0 {
		t.Fatalf("model calls = %d, want zero after caller context ended", testModel.calls)
	}
}

type countingCompactionLLM struct {
	inner model.LLM
	calls int
}

type compactionRequestCaptureModel struct {
	request *model.Request
}

func (*compactionRequestCaptureModel) Name() string { return "compaction-request-capture" }

func (m *compactionRequestCaptureModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.request = model.CloneRequest(req)
	return func(yield func(*model.StreamEvent, error) bool) {
		yield(model.StreamEventFromResponse(&model.Response{
			Message:      model.NewTextMessage(model.RoleAssistant, "Objective and current work are preserved for handoff."),
			TurnComplete: true,
			StepComplete: true,
			Status:       model.ResponseStatusCompleted,
		}), nil)
	}
}

func (m *countingCompactionLLM) Name() string { return m.inner.Name() }

func (m *countingCompactionLLM) ProviderName() string {
	if named, ok := m.inner.(interface{ ProviderName() string }); ok {
		return named.ProviderName()
	}
	return ""
}

func (m *countingCompactionLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.calls++
	return m.inner.Generate(ctx, req)
}

type retryOnceCompactionModel struct {
	calls int
	last  *model.Request
}

func (*retryOnceCompactionModel) Name() string         { return "retry-once-compaction" }
func (*retryOnceCompactionModel) ProviderName() string { return "test-provider" }

func (m *retryOnceCompactionModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	m.calls++
	m.last = model.CloneRequest(req)
	call := m.calls
	return func(yield func(*model.StreamEvent, error) bool) {
		if call == 1 {
			yield(nil, retryableCompactionError{})
			return
		}
		yield(model.StreamEventFromResponse(&model.Response{
			Message:      model.NewTextMessage(model.RoleAssistant, "Objective and current work are preserved for handoff."),
			TurnComplete: true,
			StepComplete: true,
			Status:       model.ResponseStatusCompleted,
		}), nil)
	}
}

type retryableCompactionError struct{}

func (retryableCompactionError) Error() string   { return "temporary provider failure" }
func (retryableCompactionError) Retryable() bool { return true }
func (retryableCompactionError) Temporary() bool { return true }

const manualFallbackSensitiveError = "provider failure containing private workspace detail"

type manualHotCacheModel struct {
	normalCalls            int
	compactionCalls        int
	normalServiceTiers     []model.ServiceTier
	compactionServiceTiers []model.ServiceTier
}

func (*manualHotCacheModel) Name() string         { return "manual-hot-cache" }
func (*manualHotCacheModel) ProviderName() string { return "test-provider" }

func (m *manualHotCacheModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	if isRuntimeCompactionRequest(req) {
		m.compactionCalls++
		m.compactionServiceTiers = append(m.compactionServiceTiers, req.ServiceTier)
		return func(yield func(*model.StreamEvent, error) bool) {
			yield(model.StreamEventFromResponse(&model.Response{
				Message:      model.NewTextMessage(model.RoleAssistant, "CONTEXT CHECKPOINT\n\nHot request preserved the completed turn."),
				TurnComplete: true,
				StepComplete: true,
				Status:       model.ResponseStatusCompleted,
			}), nil)
		}
	}
	m.normalCalls++
	m.normalServiceTiers = append(m.normalServiceTiers, req.ServiceTier)
	return func(yield func(*model.StreamEvent, error) bool) {
		yield(model.StreamEventFromResponse(&model.Response{
			Message:      model.NewTextMessage(model.RoleAssistant, "turn complete"),
			TurnComplete: true,
			StepComplete: true,
			Status:       model.ResponseStatusCompleted,
		}), nil)
	}
}

type manualFallbackModel struct {
	compactionCalls int
}

func (*manualFallbackModel) Name() string         { return "manual-fallback" }
func (*manualFallbackModel) ProviderName() string { return "test-provider" }

func (m *manualFallbackModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	if isRuntimeCompactionRequest(req) {
		m.compactionCalls++
		call := m.compactionCalls
		return func(yield func(*model.StreamEvent, error) bool) {
			if call == 1 {
				yield(nil, errors.New(manualFallbackSensitiveError))
				return
			}
			yield(model.StreamEventFromResponse(&model.Response{
				Message:      model.NewTextMessage(model.RoleAssistant, "CONTEXT CHECKPOINT\n\nIndependent fallback preserved the current objective."),
				TurnComplete: true,
				StepComplete: true,
				Status:       model.ResponseStatusCompleted,
			}), nil)
		}
	}
	return func(yield func(*model.StreamEvent, error) bool) {
		yield(model.StreamEventFromResponse(&model.Response{
			Message:      model.NewTextMessage(model.RoleAssistant, "turn complete"),
			TurnComplete: true,
			StepComplete: true,
			Status:       model.ResponseStatusCompleted,
		}), nil)
	}
}

func TestCompactableEventsIgnoreReplacementOverlayHistory(t *testing.T) {
	t.Parallel()

	retainedMsg := model.NewTextMessage(model.RoleUser, "Retained user text from the previous compact.")
	overlay := &session.Event{
		Type:       session.EventTypeUser,
		Visibility: session.VisibilityOverlay,
		Message:    &retainedMsg,
		Text:       retainedMsg.TextContent(),
	}
	canonical := userTextEvent("Fresh canonical user event after the latest compact.")
	events := []*session.Event{
		overlay,
		canonical,
	}

	got := compact.EventsAfterLatestCompact(events)
	if len(got) != 1 {
		t.Fatalf("compact.EventsAfterLatestCompact() count = %d, want 1 (%v)", len(got), got)
	}
	if text := eventTextForCompaction(got[0]); text != "Fresh canonical user event after the latest compact." {
		t.Fatalf("compactable event text = %q, want fresh canonical event", text)
	}
}

func TestCompactableEventsIgnoreSyntheticCheckpointPromptReplacement(t *testing.T) {
	t.Parallel()

	compactText := "CONTEXT CHECKPOINT\n\n## Current Objective\n- continue from compact"
	compactEvent := &session.Event{
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       compactText,
		Meta: map[string]any{
			session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
				ContractVersion: compact.CompactContractVersion,
				Generator:       "model_markdown",
			}),
		},
	}
	next := userTextEvent("Fresh canonical user event after the latest compact.")
	events := []*session.Event{compactEvent, next}

	promptEvents := compact.PromptEventsFromLatestCompact(events)
	if len(promptEvents) != 2 || eventTextForCompaction(promptEvents[0]) != compactText {
		t.Fatalf("PromptEventsFromLatestCompact() = %+v, want checkpoint replacement plus next event", promptEvents)
	}

	got := compact.EventsAfterLatestCompact(events)
	if len(got) != 1 {
		t.Fatalf("compact.EventsAfterLatestCompact() count = %d, want only post-compact event (%+v)", len(got), got)
	}
	if text := eventTextForCompaction(got[0]); text != "Fresh canonical user event after the latest compact." {
		t.Fatalf("compactable event text = %q, want fresh canonical event", text)
	}
}

func TestOverflowCompactionPreservesPersistedCurrentTurnTail(t *testing.T) {
	t.Parallel()

	prior := userTextEvent("prior turn")
	prior.ID = "event-prior"
	current := userTextEvent("current turn")
	current.ID = "event-current"
	current.IdempotencyKey = "input-current"
	toolResult := &session.Event{ID: "event-tool-result", Type: session.EventTypeToolResult}

	source, pending := overflowCompactionEvents([]*session.Event{prior, current, toolResult}, []*session.Event{current})
	if len(source) != 1 || source[0].ID != prior.ID {
		t.Fatalf("overflow source events = %+v, want prior history", source)
	}
	if len(pending) != 2 || pending[0].ID != current.ID || pending[1].ID != toolResult.ID {
		t.Fatalf("overflow pending events = %+v, want current input and result", pending)
	}

	source, pending = overflowCompactionEvents([]*session.Event{prior, current}, []*session.Event{current})
	if len(source) != 1 || source[0].ID != prior.ID {
		t.Fatalf("pre-tool overflow source events = %+v, want history before current input", source)
	}
	if len(pending) != 1 || pending[0].ID != current.ID {
		t.Fatalf("pre-tool overflow pending events = %+v, want exact current input", pending)
	}

	unpersisted := userTextEvent("unpersisted current turn")
	unpersisted.ID = "event-unpersisted"
	unpersisted.IdempotencyKey = "input-unpersisted"
	source, pending = overflowCompactionEvents([]*session.Event{prior}, []*session.Event{unpersisted})
	if len(source) != 1 || source[0].ID != prior.ID {
		t.Fatalf("unpersisted overflow source events = %+v, want prior durable history", source)
	}
	if len(pending) != 1 || pending[0].ID != unpersisted.ID {
		t.Fatalf("unpersisted overflow pending events = %+v, want current input", pending)
	}
}

func TestRuntimeRecoversFromContextOverflowByCompactingMidTurn(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-overflow")
	appendTestEvent(t, sessions, activeSession.SessionRef, userTextEvent(strings.Repeat("prior evidence for test recovery; ", 90)))
	testModel := &overflowRecoveryModel{t: t}
	targetTool := tool.NamedTool{
		Def: tool.Definition{
			Name:        "ECHO",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		},
		Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
			return tool.Result{
				Content: []tool.ContentBlock{
					tool.StructuredContent{Value: []byte(`{"value":"pong"}`)},
				},
			}, nil
		},
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Use tools when necessary.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.95,
			ForceWatermarkRatio:        0.99,
			DefaultContextWindowTokens: 8192,
			ReserveOutputTokens:        16,
			SafetyMarginTokens:         8,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "Use ECHO and then finish.",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
			Tools: []tool.Tool{targetTool},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := result.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatalf("runner error = %v", err)
	}

	var finalText string
	sawCompactNotice := false
	for _, event := range capture.Events() {
		if event != nil && event.Type == session.EventTypeAssistant {
			finalText = strings.TrimSpace(session.EventText(event))
		}
		if notice, ok := session.NoticeOf(event); ok && notice.Text == compactNoticeLabel {
			sawCompactNotice = true
		}
	}
	if finalText != "recovered after compact" {
		t.Fatalf("finalText = %q, want %q", finalText, "recovered after compact")
	}
	if !sawCompactNotice {
		t.Fatal("expected live compact notice after overflow recovery")
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
	if !testModel.sawCheckpointOnRetry {
		t.Fatal("expected retry to see compact checkpoint with tool result continuity")
	}

	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	sawCompact := false
	for _, event := range loaded.Events {
		if event != nil && event.Type == session.EventTypeCompact {
			sawCompact = true

		}
	}
	if !sawCompact {
		t.Fatal("expected compact event after overflow recovery")
	}
	compactEvent, ok := latestCompactEventForTest(loaded.Events)
	if !ok {
		t.Fatal("expected latest compact event")
	}
	inputTurnID := ""
	for _, event := range loaded.Events {
		if event != nil && event.Type == session.EventTypeUser &&
			strings.Contains(session.EventText(event), "Use ECHO and then finish.") && event.Scope != nil {
			inputTurnID = strings.TrimSpace(event.Scope.TurnID)
			break
		}
	}
	compactTurnID := ""
	if compactEvent.Scope != nil {
		compactTurnID = strings.TrimSpace(compactEvent.Scope.TurnID)
	}
	if inputTurnID == "" || compactTurnID != inputTurnID {
		t.Fatalf("overflow compact TurnID = %q, input TurnID = %q; want the causative Turn identity", compactTurnID, inputTurnID)
	}
	data, ok := session.CheckpointDataFromEvent(compactEvent)
	if !ok {
		t.Fatalf("compact metadata missing compact payload: %+v", compactEvent.Meta)
	}
	if data.SourceEventCount == 0 {
		t.Fatalf("compact source event count = %d, want > 0", data.SourceEventCount)
	}
	promptEvents := compact.PromptEventsFromLatestCompact(loaded.Events)
	if len(promptEvents) != 5 || session.EventTypeOf(promptEvents[0]) != session.EventTypeCompact || session.EventTypeOf(promptEvents[3]) != session.EventTypeToolResult {
		t.Fatalf("prompt events after compact = %+v, want checkpoint followed by original current input, call and result", promptEvents)
	}
}

func TestRuntimeAutoCompactsBeforePostToolModelRequest(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-step-watermark")
	testModel := &stepWatermarkModel{t: t}
	targetTool := tool.NamedTool{
		Def: tool.Definition{
			Name:        "ECHO",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		},
		Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
			return tool.Result{
				Content: []tool.ContentBlock{
					tool.StructuredContent{Value: []byte(`{"value":"pong","detail":"tool result that must survive step-level compact"}`)},
				},
			}, nil
		},
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Use tools when necessary.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.80,
			ForceWatermarkRatio:        0.90,
			DefaultContextWindowTokens: 256,
			ReserveOutputTokens:        32,
			SafetyMarginTokens:         16,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "Use ECHO and then finish.",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
			Tools: []tool.Tool{targetTool},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := result.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatalf("runner error = %v", err)
	}

	var finalText string
	sawCompactNotice := false
	for _, event := range capture.Events() {
		if event != nil && event.Type == session.EventTypeAssistant {
			finalText = strings.TrimSpace(session.EventText(event))
		}
		if notice, ok := session.NoticeOf(event); ok && notice.Text == compactNoticeLabel {
			sawCompactNotice = true
		}
	}
	if finalText != "recovered after step compact" {
		t.Fatalf("finalText = %q, want %q", finalText, "recovered after step compact")
	}
	if !sawCompactNotice {
		t.Fatal("expected live compact notice before post-tool model request")
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
	if testModel.normalCalls != 2 {
		t.Fatalf("normalCalls = %d, want 2 (initial tool call plus post-compact retry)", testModel.normalCalls)
	}
	if !testModel.sawCheckpointOnRetry {
		t.Fatal("expected post-compact model request to see checkpoint")
	}

	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	compactEvent, ok := latestCompactEventForTest(loaded.Events)
	if !ok {
		t.Fatal("expected durable compact event")
	}
	data, ok := session.CheckpointDataFromEvent(compactEvent)
	if !ok {
		t.Fatalf("compact metadata missing compact payload: %+v", compactEvent.Meta)
	}
	if data.Trigger != "model_request_context_limit" {
		t.Fatalf("compact trigger = %q, want model_request_context_limit", data.Trigger)
	}
	if !strings.Contains(strings.ToLower(session.EventText(compactEvent)), "tool result") {
		t.Fatalf("compact event text = %q, want tool result continuity", session.EventText(compactEvent))
	}
}

func TestRuntimeDoesNotCompactProductionSizedInlineImagesBelowProviderWatermark(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-inline-image-provider-usage")
	for i, size := range []int{403992, 175800, 388608} {
		message := model.NewMessage(
			model.RoleUser,
			model.NewTextPart("Screenshot attached for diagnosis."),
			model.NewMediaPart(
				model.MediaModalityImage,
				model.MediaSource{
					Kind: model.MediaSourceInline,
					Data: strings.Repeat(string(rune('A'+i)), size),
				},
				"image/png",
				fmt.Sprintf("screenshot-%d.png", i+1),
			),
		)
		appendTestEvent(t, sessions, activeSession.SessionRef, &session.Event{
			Type:       session.EventTypeUser,
			Visibility: session.VisibilityCanonical,
			Message:    &message,
			Text:       message.TextContent(),
		})
		appendTestEvent(t, sessions, activeSession.SessionRef, assistantEvent("Screenshot received."))
	}

	testModel := &attachmentUsageModel{t: t}
	targetTool := tool.NamedTool{
		Def: tool.Definition{
			Name:        "ECHO",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		},
		Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
			return tool.Result{
				Content: []tool.ContentBlock{tool.StructuredContent{Value: []byte(`{"value":"pong"}`)}},
			}, nil
		},
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Use tools when necessary.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			DefaultContextWindowTokens: 258400,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "Use ECHO and then finish.",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
			Tools: []tool.Tool{targetTool},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := result.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatalf("runner error = %v", err)
	}

	var finalText string
	sawCompactNotice := false
	sawCompactActivity := false
	for _, event := range capture.Events() {
		if event != nil && event.Type == session.EventTypeAssistant {
			finalText = strings.TrimSpace(session.EventText(event))
		}
		if notice, ok := session.NoticeOf(event); ok && notice.Text == compactNoticeLabel {
			sawCompactNotice = true
		}
		if event != nil && event.Lifecycle != nil &&
			event.Lifecycle.Status == session.LifecycleStatusContextCompacting {
			sawCompactActivity = true
		}
	}
	if finalText != "completed without false compact" {
		t.Fatalf("finalText = %q, want completed response", finalText)
	}
	if sawCompactNotice || sawCompactActivity {
		t.Fatalf("unexpected compact activity below provider watermark: notice=%v activity=%v", sawCompactNotice, sawCompactActivity)
	}
	if testModel.compactionCalls != 0 {
		t.Fatalf("compactionCalls = %d, want 0", testModel.compactionCalls)
	}
	if testModel.normalCalls != 2 {
		t.Fatalf("normalCalls = %d, want 2", testModel.normalCalls)
	}

	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	for _, event := range loaded.Events {
		if event != nil && event.Type == session.EventTypeCompact {
			t.Fatalf("unexpected durable compact event: %+v", event)
		}
	}
}

func TestRuntimeAutoCompactFailurePublishesLiveNotice(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-step-watermark-failure")
	testModel := &stepWatermarkModel{
		t:             t,
		compactionErr: errors.New("model: llm request failed after 5 retries: streaming is required for operations that may take longer than 10 minutes"),
	}
	targetTool := tool.NamedTool{
		Def: tool.Definition{
			Name:        "ECHO",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		},
		Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
			return tool.Result{
				Content: []tool.ContentBlock{
					tool.StructuredContent{Value: []byte(`{"value":"pong","detail":"tool result before failed compact"}`)},
				},
			}, nil
		},
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Use tools when necessary.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             0.80,
			ForceWatermarkRatio:        0.90,
			DefaultContextWindowTokens: 256,
			ReserveOutputTokens:        32,
			SafetyMarginTokens:         16,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "Use ECHO and then finish.",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
			Tools: []tool.Tool{targetTool},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	seqErr := result.Handle.WaitCompletion(t.Context())
	events := capture.Events()
	if seqErr == nil {
		t.Fatal("runner error = nil, want compact failure")
	}
	if !strings.Contains(seqErr.Error(), "streaming is required") {
		t.Fatalf("runner error = %v, want compact provider detail", seqErr)
	}
	activityIndex := slices.IndexFunc(events, func(event *session.Event) bool {
		return event != nil && event.Lifecycle != nil &&
			event.Lifecycle.Status == session.LifecycleStatusContextCompacting
	})
	noticeIndex := slices.IndexFunc(events, func(event *session.Event) bool {
		notice, ok := session.NoticeOf(event)
		return ok &&
			notice.Level == "warning" &&
			notice.Kind == session.EventNoticeKindCompactFailed &&
			strings.Contains(notice.Text, compactFailureNoticeLabel) &&
			strings.Contains(notice.Text, "streaming is required")
	})
	if activityIndex < 0 || noticeIndex < 0 || activityIndex > noticeIndex {
		t.Fatalf("runner events = %#v, want compact activity before compact failure notice", events)
	}
	if events[noticeIndex].Visibility != session.VisibilityUIOnly {
		t.Fatalf("compact failure notice visibility = %q, want ui_only", events[noticeIndex].Visibility)
	}
	toolResultIndex := slices.IndexFunc(events, func(event *session.Event) bool {
		return event != nil && event.Type == session.EventTypeToolResult
	})
	if toolResultIndex < 0 || toolResultIndex > noticeIndex {
		t.Fatalf("runner events = %#v, want tool result before compact failure notice", events)
	}

	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	for _, event := range loaded.Events {
		if session.IsNotice(event) {
			t.Fatalf("compact failure notice must not be persisted: %#v", event)
		}
		if event != nil && event.Lifecycle != nil &&
			event.Lifecycle.Status == session.LifecycleStatusContextCompacting {
			t.Fatalf("transient compact activity was persisted: %+v", event)
		}
		if event != nil && event.Type == session.EventTypeCompact {
			t.Fatalf("failed compact must not persist compact event: %#v", event)
		}
	}
}

func TestRuntimeCompactsAfterRetryExhaustedAtHighWater(t *testing.T) {
	t.Parallel()

	sessions, activeSession := newTestSessionService(t, "sess-compact-retry-exhausted-high-water")
	testModel := &retryExhaustedHighWaterModel{t: t}
	targetTool := tool.NamedTool{
		Def: tool.Definition{
			Name:        "ECHO",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		},
		Invoke: func(_ context.Context, call tool.Call) (tool.Result, error) {
			return tool.Result{
				Content: []tool.ContentBlock{
					tool.StructuredContent{Value: []byte(`{"value":"pong","detail":"retry exhausted high-water tool result"}`)},
				},
			}, nil
		},
	}

	runtime, err := New(Config{
		Sessions: sessions,
		AgentFactory: chat.Factory{
			SystemPrompt: "Use tools when necessary.",
		},
		Compaction: CompactionConfig{
			Enabled:                    true,
			WatermarkRatio:             10.0,
			ForceWatermarkRatio:        10.0,
			DefaultContextWindowTokens: 256,
			ReserveOutputTokens:        8,
			SafetyMarginTokens:         4,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	capture := &testSourceCapture{}
	result, err := runtime.Run(context.Background(), agent.RunRequest{
		SessionRef:     activeSession.SessionRef,
		Input:          "Use ECHO and then finish.",
		SourceObserver: capture,
		AgentSpec: agent.AgentSpec{
			Name:  "chat",
			Model: testModel,
			Tools: []tool.Tool{targetTool},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := result.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatalf("runner error = %v", err)
	}

	var finalText string
	sawCompactNotice := false
	for _, event := range capture.Events() {
		if event != nil && event.Type == session.EventTypeAssistant {
			finalText = strings.TrimSpace(session.EventText(event))
		}
		if notice, ok := session.NoticeOf(event); ok && notice.Text == compactNoticeLabel {
			sawCompactNotice = true
		}
	}
	if finalText != "recovered after retry exhausted compact" {
		t.Fatalf("finalText = %q, want %q", finalText, "recovered after retry exhausted compact")
	}
	if !sawCompactNotice {
		t.Fatal("expected live compact notice after retry-exhausted high-water failure")
	}
	if testModel.compactionCalls != 1 {
		t.Fatalf("compactionCalls = %d, want 1", testModel.compactionCalls)
	}
	if testModel.normalCalls != 3 {
		t.Fatalf("normalCalls = %d, want 3 (initial tool call, failed post-tool request, retry after compact)", testModel.normalCalls)
	}
	if !testModel.sawPostToolRetryRequest {
		t.Fatal("expected high-water request to reach model before retry-exhausted fallback")
	}
	if !testModel.sawCheckpointOnRetry {
		t.Fatal("expected retry after compact to see checkpoint")
	}

	loaded, err := sessions.LoadSession(context.Background(), session.LoadSessionRequest{
		SessionRef: activeSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	compactEvent, ok := latestCompactEventForTest(loaded.Events)
	if !ok {
		t.Fatal("expected durable compact event")
	}
	data, ok := session.CheckpointDataFromEvent(compactEvent)
	if !ok {
		t.Fatalf("compact metadata missing compact payload: %+v", compactEvent.Meta)
	}
	if data.Trigger != "model_request_retry_exhausted_high_water" {
		t.Fatalf("compact trigger = %q, want model_request_retry_exhausted_high_water", data.Trigger)
	}
	if !strings.Contains(strings.ToLower(session.EventText(compactEvent)), "retry exhausted high-water tool result") {
		t.Fatalf("compact event text = %q, want tool result continuity", session.EventText(compactEvent))
	}
}

type compactDeadlineModel struct {
	calls int
}

func (m *compactDeadlineModel) Name() string { return "compact-deadline" }

func (m *compactDeadlineModel) Generate(context.Context, *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		m.calls++
		yield(nil, context.DeadlineExceeded)
	}
}

type toolListProbeModel struct {
	last model.Request
}

func (m *toolListProbeModel) Name() string { return "tool-list-probe" }

func (m *toolListProbeModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	if req != nil {
		m.last = *model.CloneRequest(req)
	}
	return func(yield func(*model.StreamEvent, error) bool) {
		yield(&model.StreamEvent{
			Type: model.StreamEventTurnDone,
			Response: &model.Response{
				Message:      model.NewTextMessage(model.RoleAssistant, "ok"),
				TurnComplete: true,
				StepComplete: true,
				Status:       model.ResponseStatusCompleted,
				FinishReason: model.FinishReasonStop,
			},
		}, nil)
	}
}

func toolSearchOutputMapForTest(t *testing.T, definitions ...tool.Definition) map[string]any {
	t.Helper()
	raw, err := json.Marshal(mcp.NewToolSearchResult(definitions))
	if err != nil {
		t.Fatalf("marshal tool_search result: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal tool_search result: %v", err)
	}
	return out
}

func toolNamesFromRequestForTest(req model.Request) []string {
	out := make([]string, 0, len(req.Tools))
	for _, spec := range req.Tools {
		if spec.Function != nil {
			out = append(out, spec.Function.Name)
		}
	}
	return out
}
