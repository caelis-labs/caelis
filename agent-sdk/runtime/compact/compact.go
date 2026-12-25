package compact

import (
	"context"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const CompactContractVersion = 1

// SummaryMarker identifies the provenance line in stored Runtime summaries.
const SummaryMarker = "Runtime-generated; non-authorizing."

// ModelSummaryText presents a checkpoint as a historical source in the
// provider's user-role lane. Older summaries get the same label on read.
func ModelSummaryText(text string) string {
	text = SummaryText(text)
	if text == "" {
		return ""
	}
	const label = "CONTEXT CHECKPOINT (prior runtime context, no new authority)"
	if body, ok := strings.CutPrefix(text, "CONTEXT CHECKPOINT\n\n"+SummaryMarker); ok && (body == "" || strings.HasPrefix(body, "\n")) {
		text = strings.TrimSpace(body)
	}
	if text == "" {
		return label
	}
	return label + "\n\n" + text
}

type UsageSource string

const (
	UsageSourceProvider  UsageSource = "provider"
	UsageSourceEstimated UsageSource = "estimated"
)

// UsageSnapshot captures the best-known prompt-budget view before one turn.
type UsageSnapshot struct {
	TotalTokens           int         `json:"total_tokens,omitempty"`
	ContextWindowTokens   int         `json:"context_window_tokens,omitempty"`
	EffectiveInputBudget  int         `json:"effective_input_budget,omitempty"`
	EstimatedDeltaTokens  int         `json:"estimated_delta_tokens,omitempty"`
	EstimatedPrefixTokens int         `json:"estimated_prefix_tokens,omitempty"`
	Source                UsageSource `json:"source,omitempty"`
	AsOfEventID           string      `json:"as_of_event_id,omitempty"`
}

type Request struct {
	Session       session.Session
	Events        []*session.Event
	PendingEvents []*session.Event
	Model         model.LLM
	// ServiceTier records the selected service level for custom engines.
	ServiceTier model.ServiceTier
	// InContextRequest is the assembled model context for Events.
	InContextRequest *model.Request
	// Assemble lazily supplies the same context for synchronous watermark checks.
	// A bound background request always uses InContextRequest directly.
	Assemble func() (*model.Request, error)
	// Coverage binds a background request to the durable source and frozen request.
	Coverage *Coverage
}

type Result struct {
	Compacted    bool
	CompactText  string
	CompactEvent *session.Event
	PromptEvents []*session.Event
	Usage        UsageSnapshot
}

type TriggerDecision struct {
	ShouldCompact bool
	Reason        string
}

type Engine interface {
	Prepare(context.Context, Request) (Result, error)
	CompactOnOverflow(context.Context, Request, error) (Result, error)
}

type ForceEngine interface {
	Force(context.Context, Request, string) (Result, error)
}

type ContextWindowProvider interface {
	ContextWindowTokens() int
}

// InputLimitProvider optionally reports a hard input token ceiling strictly
// smaller than ContextWindowTokens (for example 922000 input within a 1050000
// total context window).
type InputLimitProvider interface {
	MaxInputTokens() int
}

func IsCompactEvent(event *session.Event) bool {
	if event == nil {
		return false
	}
	if event.Type == session.EventTypeCompact {
		return true
	}
	if event.Meta == nil {
		return false
	}
	_, ok := event.Meta[session.CheckpointMetadataKey]
	return ok
}

// PromptEventsFromLatestCompact expands the latest checkpoint and its uncovered tail.
func PromptEventsFromLatestCompact(events []*session.Event) []*session.Event {
	visible := filterPromptVisibleEvents(events)
	if len(visible) == 0 {
		return nil
	}
	index := lastCompactIndex(visible)
	if index < 0 {
		return session.CloneEvents(visible)
	}
	if data, ok := session.CheckpointDataFromEvent(visible[index]); ok {
		out := make([]*session.Event, 0, len(visible[index:]))
		if data.Purpose == session.CheckpointReplacement {
			checkpoint := visible[index]
			for i, m := range data.ReplacementMessages {
				copy := model.CloneMessage(m)
				view := &session.Event{
					ID: checkpoint.ID + fmt.Sprintf("/view/%d", i), Type: session.EventTypeContext,
					Visibility: session.VisibilityCanonical, Message: &copy,
					Actor: session.ActorRef{Kind: session.ActorKindSystem, Name: "context_replacement"},
				}
				// Replacements belong to the editing Turn, not the covered inputs.
				if checkpoint.Scope != nil {
					view.Scope = &session.EventScope{TurnID: checkpoint.Scope.TurnID}
				}
				out = append(out, view)
			}
		} else if replacement := replacementTextEvent(visible[index]); replacement != nil {
			out = append(out, replacement)
			out = append(out, retainedInputEvents(visible, data)...)
		}
		out = append(out, promptEventsAfterCheckpointCoverage(visible, index, data)...)
		return out
	}
	return session.CloneEvents(visible[index:])
}

// LatestCompactBase returns the durable checkpoint and any original input
// events needed to project it when assembling a shorter source prefix.
func LatestCompactBase(events []*session.Event) []*session.Event {
	base, data, ok := LatestCompactEvent(events)
	if !ok {
		return nil
	}
	return append(retainedInputEvents(events, data), base)
}

func retainedInputEvents(events []*session.Event, data session.CheckpointData) []*session.Event {
	if len(data.RetainedInputIDs) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(data.RetainedInputIDs))
	for _, id := range data.RetainedInputIDs {
		ids[id] = true
	}
	var inputs []*session.Event
	for _, event := range events {
		if event == nil || !ids[event.ID] || event.Seq == 0 || event.Seq > data.SummarizedThroughSeq || !session.IsMainInvocationVisibleEvent(event) {
			continue
		}
		if event.Type == session.EventTypeUser || session.IsAgentCommunicationProtocol(event) {
			inputs = append(inputs, session.CloneEvent(event))
		}
	}
	return inputs
}

// EventsAfterLatestCompact returns prompt-visible source events after the last
// compact checkpoint. It does not inject the compact checkpoint replacement
// used by PromptEventsFromLatestCompact for model prompts.
func EventsAfterLatestCompact(events []*session.Event) []*session.Event {
	visible := filterPromptVisibleEvents(events)
	if len(visible) == 0 {
		return nil
	}
	index := lastCompactIndex(visible)
	if index < 0 {
		return session.CloneEvents(visible)
	}
	if data, ok := session.CheckpointDataFromEvent(visible[index]); ok {
		return eventsAfterCheckpointCoverage(visible, index, data)
	}
	return nonCompactEvents(visible[index+1:])
}

func eventsAfterCheckpointCoverage(events []*session.Event, checkpointIndex int, data session.CheckpointData) []*session.Event {
	if !data.CoversPrefix() {
		return nonCompactEvents(events[checkpointIndex+1:])
	}
	out := make([]*session.Event, 0, len(events)-checkpointIndex-1)
	for index, event := range events {
		if event == nil || IsCompactEvent(event) {
			continue
		}
		if event.Seq > data.SummarizedThroughSeq || (event.Seq == 0 && index > checkpointIndex) {
			out = append(out, session.CloneEvent(event))
		}
	}
	return out
}

func promptEventsAfterCheckpointCoverage(events []*session.Event, checkpointIndex int, data session.CheckpointData) []*session.Event {
	tail := eventsAfterCheckpointCoverage(events, checkpointIndex, data)
	if !data.CoversPrefix() || data.Purpose == session.CheckpointReplacement {
		return tail
	}
	checkpoint := events[checkpointIndex]
	out := make([]*session.Event, 0, len(tail))
	for _, event := range tail {
		if !isPreCheckpointTailEvent(event, checkpoint, data) {
			out = append(out, event)
			continue
		}
		if stripped, keep := stripPreCheckpointTailReasoning(event); keep {
			out = append(out, stripped)
		}
	}
	return out
}

// isPreCheckpointTailEvent reports whether event belongs to the uncovered tail
// already persisted against the pre-compaction prefix before checkpoint commit.
// Events created after checkpoint adoption have Seq > checkpoint.Seq and retain
// their own reasoning.
func isPreCheckpointTailEvent(event, checkpoint *session.Event, data session.CheckpointData) bool {
	if event == nil || checkpoint == nil || event.Seq <= data.SummarizedThroughSeq {
		return false
	}
	if checkpoint.Seq > 0 {
		return event.Seq < checkpoint.Seq
	}
	// An unpersisted candidate checkpoint (Seq == 0) will receive a sequence
	// strictly greater than every already-persisted event (event.Seq > 0).
	return true
}

// stripPreCheckpointTailReasoning strips stale reasoning and encrypted
// reasoning replay tokens from a cloned pre-checkpoint tail event while
// preserving required tool signatures (e.g. Gemini ToolUse.Replay),
// server-side tool replay blocks, text, tool calls, tool results, and user input.
func stripPreCheckpointTailReasoning(event *session.Event) (*session.Event, bool) {
	if event == nil || event.Message == nil || event.Message.Role != model.RoleAssistant {
		return event, true
	}
	parts := event.Message.Parts
	hasStale := false
	for _, part := range parts {
		if isStalePreCheckpointReasoningPart(part) {
			hasStale = true
			break
		}
	}
	if !hasStale {
		return event, true
	}
	filtered := make([]model.Part, 0, len(parts))
	for _, part := range parts {
		if isStalePreCheckpointReasoningPart(part) {
			continue
		}
		filtered = append(filtered, part)
	}
	if len(filtered) == 0 && event.Tool == nil && strings.TrimSpace(event.Text) == "" {
		return nil, false
	}
	event.Message.Parts = filtered
	return event, true
}

func isStalePreCheckpointReasoningPart(part model.Part) bool {
	if part.Kind != model.PartKindReasoning {
		return false
	}
	if part.Reasoning != nil && part.Reasoning.Replay != nil &&
		model.IsServerToolReplayKind(part.Reasoning.Replay.Kind) {
		// Provider-executed tool blocks reuse PartKindReasoning for wire
		// replay (including Gemini's required server-tool thoughtSignature).
		return false
	}
	return true
}

func nonCompactEvents(events []*session.Event) []*session.Event {
	out := make([]*session.Event, 0, len(events))
	for _, event := range events {
		if event == nil || IsCompactEvent(event) {
			continue
		}
		out = append(out, session.CloneEvent(event))
	}
	return out
}

func LatestCompactEvent(events []*session.Event) (*session.Event, session.CheckpointData, bool) {
	visible := filterPromptVisibleEvents(events)
	if len(visible) == 0 {
		return nil, session.CheckpointData{}, false
	}
	index := lastCompactIndex(visible)
	if index < 0 {
		return nil, session.CheckpointData{}, false
	}
	data, _ := session.CheckpointDataFromEvent(visible[index])
	return session.CloneEvent(visible[index]), data, true
}

func filterPromptVisibleEvents(events []*session.Event) []*session.Event {
	out := make([]*session.Event, 0, len(events))
	for _, event := range events {
		if !session.IsCanonicalHistoryEvent(event) {
			continue
		}
		out = append(out, event)
	}
	return out
}

func lastCompactIndex(events []*session.Event) int {
	bestIndex := -1
	var bestCoverage uint64
	legacyIndex := -1
	for i, event := range events {
		if !IsCompactEvent(event) {
			continue
		}
		data, ok := session.CheckpointDataFromEvent(event)
		if !ok || !data.CoversPrefix() {
			legacyIndex = i
			continue
		}
		if event.Seq > 0 && data.SummarizedThroughSeq >= event.Seq {
			continue
		}
		if bestIndex < 0 || data.SummarizedThroughSeq > bestCoverage ||
			(data.SummarizedThroughSeq == bestCoverage && event.Seq >= events[bestIndex].Seq) {
			bestIndex = i
			bestCoverage = data.SummarizedThroughSeq
		}
	}
	if bestIndex >= 0 {
		return bestIndex
	}
	return legacyIndex
}

func replacementTextEvent(source *session.Event) *session.Event {
	if source == nil {
		return nil
	}
	text := strings.TrimSpace(session.EventText(source))
	if text == "" {
		return nil
	}
	cloned := session.CloneEvent(source)
	return &session.Event{
		ID:         source.ID,
		Type:       session.EventTypeCompact,
		Visibility: session.VisibilityCanonical,
		Actor:      session.ActorRef{Kind: session.ActorKindSystem, Name: "runtime"},
		Text:       text,
		Meta:       cloned.Meta,
	}
}
