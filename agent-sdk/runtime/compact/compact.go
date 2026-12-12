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
		out = append(out, eventsAfterCheckpointCoverage(visible, index, data)...)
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
	if (data.ContractVersion != CompactContractVersion && data.ContractVersion != 2) || data.SummarizedThroughSeq == 0 {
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
		if !ok || (data.ContractVersion != CompactContractVersion && data.ContractVersion != 2) || data.SummarizedThroughSeq == 0 {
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
