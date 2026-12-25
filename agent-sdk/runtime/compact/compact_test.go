package compact

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestPromptEventsFromLatestCompactUsesPureTextPromptEvent(t *testing.T) {
	compactText := "CONTEXT CHECKPOINT\n\n## Current Objective\n- continue from compact"
	compactEvent := &session.Event{
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       compactText,
		Meta: map[string]any{
			session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
				ContractVersion: CompactContractVersion,
				Generator:       "model_markdown",
			}),
		},
	}
	next := &session.Event{
		Type:       session.EventTypeUser,
		Visibility: session.VisibilityCanonical,
		Text:       "next user turn",
	}

	got := PromptEventsFromLatestCompact([]*session.Event{compactEvent, next})
	if len(got) != 2 {
		t.Fatalf("prompt event count = %d, want 2 (%+v)", len(got), got)
	}
	if got[0].Type != session.EventTypeCompact || got[0].Visibility != session.VisibilityCanonical {
		t.Fatalf("first prompt event = %+v, want canonical compact prompt text", got[0])
	}
	if got[0].Actor.Kind != session.ActorKindSystem {
		t.Fatalf("first prompt actor = %+v, want Runtime system provenance", got[0].Actor)
	}
	if got[0].Message != nil || got[0].Protocol != nil {
		t.Fatalf("first prompt event carries duplicated structured payload: message=%+v protocol=%+v", got[0].Message, got[0].Protocol)
	}
	if got[0].Text != compactText {
		t.Fatalf("first prompt text = %q, want exact compact text", got[0].Text)
	}
	if got[1].Text != "next user turn" {
		t.Fatalf("second prompt text = %q, want next turn", got[1].Text)
	}
}

func TestEventsAfterLatestCompactDoesNotInjectPromptReplacement(t *testing.T) {
	compactText := "CONTEXT CHECKPOINT\n\n## Current Objective\n- continue from compact"
	compactEvent := &session.Event{
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       compactText,
		Meta: map[string]any{
			session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
				ContractVersion: CompactContractVersion,
				Generator:       "model_markdown",
			}),
		},
	}
	next := &session.Event{
		Type:       session.EventTypeUser,
		Visibility: session.VisibilityCanonical,
		Text:       "next user turn",
	}

	got := EventsAfterLatestCompact([]*session.Event{compactEvent, next})
	if len(got) != 1 {
		t.Fatalf("event count = %d, want only post-compact event (%+v)", len(got), got)
	}
	if got[0].Text != "next user turn" {
		t.Fatalf("first event text = %q, want next user turn", got[0].Text)
	}
}

func TestPromptEventsFromLatestCompactIgnoresLegacyReplacementHistory(t *testing.T) {
	compactEvent := &session.Event{
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       "CONTEXT CHECKPOINT\nnew compact text",
		Meta: map[string]any{
			session.CheckpointMetadataKey: map[string]any{
				"contract_version": CompactContractVersion,
				"replacement_history": []map[string]any{{
					"text": "legacy retained instruction",
				}},
			},
		},
	}

	got := PromptEventsFromLatestCompact([]*session.Event{compactEvent})
	if len(got) != 1 {
		t.Fatalf("prompt event count = %d, want 1 (%+v)", len(got), got)
	}
	if got[0].Text != "CONTEXT CHECKPOINT\nnew compact text" {
		t.Fatalf("prompt text = %q, want current compact text", got[0].Text)
	}
	if got[0].Message != nil || got[0].Protocol != nil {
		t.Fatalf("prompt overlay should be pure text, got message=%+v protocol=%+v", got[0].Message, got[0].Protocol)
	}
}

func TestPromptEventsFromLatestCompactIgnoresLegacyRetainedInputs(t *testing.T) {
	compactText := "CONTEXT CHECKPOINT\nlegacy summary"
	compactEvent := &session.Event{
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       compactText,
		Meta: map[string]any{
			session.CheckpointMetadataKey: map[string]any{
				"contract_version":     CompactContractVersion,
				"retained_user_inputs": []string{"legacy user constraint", "legacy user constraint", ""},
			},
		},
	}

	got := PromptEventsFromLatestCompact([]*session.Event{compactEvent})
	if len(got) != 1 {
		t.Fatalf("prompt event count = %d, want compact text only (%+v)", len(got), got)
	}
	if got[0].Text != compactText {
		t.Fatalf("prompt text = %q, want compact text", got[0].Text)
	}
}

func TestPromptEventsSelectsValidCheckpointWithHighestCoveredSeq(t *testing.T) {
	t.Parallel()

	checkpoint := func(seq uint64, covered uint64, text string) *session.Event {
		return &session.Event{
			Seq:        seq,
			Type:       session.EventTypeCompact,
			Visibility: session.VisibilityCanonical,
			Text:       text,
			Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
				ContractVersion:      CompactContractVersion,
				SummarizedThroughSeq: covered,
			})},
		}
	}
	events := []*session.Event{
		{Seq: 1, Type: session.EventTypeUser, Visibility: session.VisibilityCanonical, Text: "old"},
		checkpoint(8, 7, "highest coverage"),
		{Seq: 9, Type: session.EventTypeUser, Visibility: session.VisibilityCanonical, Text: "after high"},
		checkpoint(10, 3, "late but stale"),
	}
	got := PromptEventsFromLatestCompact(events)
	if len(got) != 2 || got[0].Text != "highest coverage" || got[1].Text != "after high" {
		t.Fatalf("PromptEventsFromLatestCompact() = %#v, want highest-coverage checkpoint plus later events", got)
	}
}

func TestPromptEventsKeepCoveredSequenceSuccessorStoredBeforeCheckpoint(t *testing.T) {
	t.Parallel()

	concurrent := &session.Event{
		Seq:        11,
		Type:       session.EventTypeUser,
		Visibility: session.VisibilityCanonical,
		Text:       "concurrent unsummarized fact",
	}
	checkpoint := &session.Event{
		Seq:        12,
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Text:       "summary through sequence 10",
		Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
			ContractVersion:      CompactContractVersion,
			SummarizedThroughSeq: 10,
		})},
	}

	got := PromptEventsFromLatestCompact([]*session.Event{
		{Seq: 10, Type: session.EventTypeAssistant, Visibility: session.VisibilityCanonical, Text: "summarized fact"},
		concurrent,
		checkpoint,
	})
	if len(got) != 2 || got[0].Text != checkpoint.Text || got[1].Text != concurrent.Text {
		t.Fatalf("PromptEventsFromLatestCompact() = %#v, want checkpoint plus Seq 11 fact", got)
	}

	after := EventsAfterLatestCompact([]*session.Event{concurrent, checkpoint})
	if len(after) != 1 || after[0].Seq != concurrent.Seq || after[0].Text != concurrent.Text {
		t.Fatalf("EventsAfterLatestCompact() = %#v, want Seq 11 fact", after)
	}
}

func TestPromptEventsStripStalePreCheckpointTailReasoningAndKeepRequiredReplay(t *testing.T) {
	t.Parallel()

	visible := func(s string) *string { return &s }
	staleReasoningOnly := &session.Event{
		Seq: 4, Type: session.EventTypeAssistant, Visibility: session.VisibilityCanonical,
		Message: &model.Message{Role: model.RoleAssistant, Parts: []model.Part{
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility: model.ReasoningVisibilityTokenOnly,
				Replay:     &model.ReplayMeta{Provider: "openai", Kind: "reasoning_encrypted_content", Token: "enc-old"},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility:  model.ReasoningVisibilityVisible,
				VisibleText: visible("stale openai reasoning text"),
				Replay:      &model.ReplayMeta{Provider: "openai", Kind: "reasoning_text", Token: "raw-old"},
			}},
		}},
	}
	staleWithToolsAndServerReplay := &session.Event{
		Seq: 5, Type: session.EventTypeToolCall, Visibility: session.VisibilityCanonical,
		Message: &model.Message{Role: model.RoleAssistant, Parts: []model.Part{
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility:  model.ReasoningVisibilityVisible,
				VisibleText: visible("stale anthropic thinking"),
				Replay:      &model.ReplayMeta{Provider: "anthropic", Kind: "thinking_signature", Token: "sig-old"},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility:      model.ReasoningVisibilityRedacted,
				ProviderDetails: map[string]json.RawMessage{"data": json.RawMessage(`"redacted-old"`)},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility: model.ReasoningVisibilityTokenOnly,
				Replay:     &model.ReplayMeta{Provider: "anthropic", Kind: "server_tool_use", Token: `{"type":"server_tool_use","id":"srv_1"}`},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility: model.ReasoningVisibilityTokenOnly,
				Replay:     &model.ReplayMeta{Provider: "anthropic", Kind: "web_search_tool_result", Token: `{"type":"web_search_tool_result","tool_use_id":"srv_1"}`},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility: model.ReasoningVisibilityTokenOnly,
				Replay:     &model.ReplayMeta{Provider: "gemini", Kind: "server_tool_call", Token: `{"call":"gem_1"}`},
			}},
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility: model.ReasoningVisibilityTokenOnly,
				Replay:     &model.ReplayMeta{Provider: "gemini", Kind: "server_tool_response", Token: `{"resp":"gem_1"}`},
			}},
			{Kind: model.PartKindToolUse, ToolUse: &model.ToolUsePart{
				ID: "call-1", Name: "lookup", Input: json.RawMessage(`{"q":"ok"}`),
				Replay: &model.ReplayMeta{Provider: "gemini", Kind: "thought_signature", Token: "gem-tool-sig"},
			}},
			model.NewTextPart("kept assistant visible text"),
		}},
	}
	postCheckpointFresh := &session.Event{
		Seq: 7, Type: session.EventTypeAssistant, Visibility: session.VisibilityCanonical,
		Message: &model.Message{Role: model.RoleAssistant, Parts: []model.Part{
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{
				Visibility:  model.ReasoningVisibilityVisible,
				VisibleText: visible("fresh post-checkpoint reasoning"),
				Replay:      &model.ReplayMeta{Provider: "openai", Kind: "reasoning_encrypted_content", Token: "enc-fresh"},
			}},
			model.NewTextPart("fresh answer"),
		}},
	}
	checkpoint := &session.Event{
		Seq: 6, Type: session.EventTypeCompact, Visibility: session.VisibilityCanonical,
		Text: "CONTEXT CHECKPOINT\nsummary through 3",
		Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
			ContractVersion: CompactContractVersion, Revision: 1, SummarizedThroughSeq: 3, SummarizedThroughID: "e3", SourceEventCount: 3,
		})},
	}

	input := []*session.Event{
		{Seq: 3, ID: "e3", Type: session.EventTypeUser, Visibility: session.VisibilityCanonical, Text: "covered"},
		staleReasoningOnly,
		staleWithToolsAndServerReplay,
		checkpoint,
		postCheckpointFresh,
	}
	beforeJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}

	// Both persisted (Seq=6) and unpersisted candidate (Seq=0) must produce identical tail filtering.
	gotPersisted := PromptEventsFromLatestCompact(input)
	if len(gotPersisted) != 3 {
		t.Fatalf("persisted prompt events = %d, want 3 (checkpoint, stripped tail, post-checkpoint): %+v", len(gotPersisted), gotPersisted)
	}
	if gotPersisted[1].Seq != 5 {
		t.Fatalf("expected pure-reasoning seq 4 omitted and seq 5 retained; got seq=%d", gotPersisted[1].Seq)
	}
	parts := gotPersisted[1].Message.Parts
	if len(parts) != 6 {
		t.Fatalf("tail parts = %d, want 4 server-tool replays + 1 tool_use + 1 text: %+v", len(parts), parts)
	}
	for _, p := range parts {
		if p.Kind == model.PartKindReasoning {
			if p.Reasoning == nil || p.Reasoning.Replay == nil {
				t.Fatalf("unexpected non-server reasoning survived: %+v", p)
			}
			switch p.Reasoning.Replay.Kind {
			case "server_tool_use", "web_search_tool_result", "server_tool_call", "server_tool_response":
			default:
				t.Fatalf("stale reasoning replay kind survived: %q", p.Reasoning.Replay.Kind)
			}
		}
		if p.Kind == model.PartKindToolUse {
			if p.ToolUse == nil || p.ToolUse.Replay == nil || p.ToolUse.Replay.Token != "gem-tool-sig" {
				t.Fatalf("required Gemini tool signature lost: %+v", p.ToolUse)
			}
		}
	}
	// Post-checkpoint reasoning must remain untouched.
	if len(gotPersisted[2].Message.Parts) != 2 || gotPersisted[2].Message.Parts[0].Kind != model.PartKindReasoning {
		t.Fatalf("post-checkpoint fresh reasoning was altered: %+v", gotPersisted[2].Message.Parts)
	}

	// Candidate with Seq=0 appended before commit must match persisted tail projection.
	unpersistedCheckpoint := session.CloneEvent(checkpoint)
	unpersistedCheckpoint.Seq = 0
	gotCandidate := PromptEventsFromLatestCompact([]*session.Event{input[0], staleReasoningOnly, staleWithToolsAndServerReplay, unpersistedCheckpoint})
	if len(gotCandidate) != 2 || !reflect.DeepEqual(gotCandidate[1].Message, gotPersisted[1].Message) {
		t.Fatalf("candidate projection differed from persisted projection:\ncandidate=%+v\npersisted=%+v", gotCandidate, gotPersisted[:2])
	}

	// Original events must never be mutated.
	afterJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeJSON) != string(afterJSON) {
		t.Fatal("PromptEventsFromLatestCompact mutated original persisted events")
	}
}

func TestPromptEventsKeepCheckpointReplacementTailReasoning(t *testing.T) {
	t.Parallel()

	visible := "kept replacement tail reasoning"
	tail := &session.Event{
		Seq: 4, Type: session.EventTypeAssistant, Visibility: session.VisibilityCanonical,
		Message: &model.Message{Role: model.RoleAssistant, Parts: []model.Part{
			{Kind: model.PartKindReasoning, Reasoning: &model.ReasoningPart{Visibility: model.ReasoningVisibilityVisible, VisibleText: &visible}},
			model.NewTextPart("answer"),
		}},
	}
	replacement := &session.Event{
		Seq: 5, Type: session.EventTypeCompact, Visibility: session.VisibilityCanonical,
		Text: "Context updated by hook",
		Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
			ContractVersion: 2, Purpose: session.CheckpointReplacement, Revision: 1,
			SummarizedThroughSeq: 3, SummarizedThroughID: "e3", SourceEventCount: 1,
			ReplacementMessages: []model.Message{model.NewTextMessage(model.RoleUser, "replaced prefix")},
		})},
	}
	got := PromptEventsFromLatestCompact([]*session.Event{
		{Seq: 3, ID: "e3", Type: session.EventTypeUser, Visibility: session.VisibilityCanonical, Text: "old"},
		tail,
		replacement,
	})
	if len(got) != 2 || got[1].Message == nil || len(got[1].Message.Parts) != 2 || got[1].Message.Parts[0].Kind != model.PartKindReasoning {
		t.Fatalf("CheckpointReplacement unexpectedly stripped tail reasoning: %+v", got)
	}
}
