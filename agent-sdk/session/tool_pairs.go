package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// ToolPair relates accepted intent to its single outcome. Calls synthesized from
// a legacy model envelope preserve that envelope's identity and batch index.
// They are a read projection, never a second persisted call or execution claim.
type ToolPair struct {
	Call    *Event
	Result  *Event
	BatchID string
}

// PairToolFacts pairs occurrences, including known pre-schema-3 partial batches.
// Ambiguous legacy IDs fail closed instead of assigning a result to another call.
func PairToolFacts(events []*Event) ([]ToolPair, error) {
	p, err := pairToolFacts(toolPairInputs(events))
	if err != nil {
		return nil, err
	}
	return p.pairs, nil
}

// PendingToolCallReader can project unresolved calls at one revision without
// exporting every historical tool result. The ordinary LoadSession fallback
// uses the same PendingToolCalls pairing and checkpoint rules.
type PendingToolCallReader interface {
	PendingToolCalls(context.Context, SessionRef) (revision uint64, calls []*Event, err error)
}

// PendingToolCalls returns isolated calls requiring repair at Turn start.
// Validate the entire sequence first, including legacy batches and late facts.
func PendingToolCalls(events []*Event) ([]*Event, error) {
	pairs, err := PairToolFacts(events)
	if err != nil {
		return nil, err
	}
	var through uint64
	for _, e := range events {
		if data, ok := CheckpointDataFromEvent(e); ok {
			through = max(through, data.SummarizedThroughSeq)
		}
	}
	var calls []*Event
	for _, pair := range pairs {
		if pair.Result == nil && (pair.Call.Seq == 0 || pair.Call.Seq > through) {
			calls = append(calls, CanonicalizeEvent(pair.Call))
		}
	}
	return calls, nil
}

// Keep the input position with each call. Neither a provider's ID nor a zero
// sequence can identify the source of an uncommitted or legacy batch.
type toolPairing struct {
	pairs        []ToolPair
	sources      []int
	byExecution  map[tool.InvocationContext]int
	byLegacyCall map[legacyCallKey][]int
}

func pairToolFacts(events []*Event) (toolPairing, error) {
	p := toolPairing{byExecution: make(map[tool.InvocationContext]int)}
	siblings := make(map[*Event]bool)
	for index, event := range events {
		if event == nil || event.Type != EventTypeToolCall || event.Tool == nil || siblings[event] {
			continue
		}
		visible := IsMainInvocationVisibleEvent(event)
		if !visible && !nestedToolFact(event) {
			continue
		}
		if visible && event.Message != nil && event.Message.ToolCallCount() > 0 {
			if err := p.addBatch(events, index, siblings); err != nil {
				return toolPairing{}, err
			}
			continue
		}
		fact := CloneEvent(event)
		if fact.Tool.Execution.ItemID == "" {
			fact.Tool.Execution = tool.InvocationContext{SessionID: event.SessionID, TurnID: turnOf(event), ItemID: "legacy:" + event.ID}
		}
		if fact.Tool.BatchID == "" && visible {
			fact.Tool.BatchID = "legacy-batch:" + event.ID
			if index > 0 && events[index-1] != nil && events[index-1].Type == EventTypeToolCall && events[index-1].Message == nil && len(p.pairs) > 0 {
				fact.Tool.BatchID = p.pairs[len(p.pairs)-1].BatchID
			}
		}
		if err := p.addCall(fact, index); err != nil {
			return toolPairing{}, err
		}
	}
	// An outcome can arrive after other batches or after a checkpoint.
	for _, event := range events {
		if event != nil && event.Type == EventTypeToolResult {
			if err := p.matchResult(event); err != nil {
				return toolPairing{}, err
			}
		}
	}
	return p, nil
}

// Nested work needs settlement and repair but never enters the main model view.
func nestedToolFact(event *Event) bool {
	return event.Tool.Parent != nil && event.Tool.Parent.Kind == "code_mode" ||
		event.Scope != nil && event.Scope.Source == "runtime_tool" && event.Tool.Execution.ItemID != ""
}

func (p *toolPairing) addCall(fact *Event, source int) error {
	key := fact.Tool.Execution
	if prior, exists := p.byExecution[key]; exists {
		return fmt.Errorf("duplicate tool occurrence %q in Turn %q at events %q and %q (seq %d)", key.ItemID, key.TurnID, p.pairs[prior].Call.ID, fact.ID, fact.Seq)
	}
	p.byExecution[key] = len(p.pairs)
	p.pairs = append(p.pairs, ToolPair{Call: fact, BatchID: fact.Tool.BatchID})
	p.sources = append(p.sources, source)
	return nil
}

func (p *toolPairing) addBatch(events []*Event, index int, siblings map[*Event]bool) error {
	event := events[index]
	batch := event.Tool.BatchID
	if batch == "" {
		batch = event.ID
		if batch == "" {
			batch = fmt.Sprintf("legacy-batch:%d", index)
		}
	}
	calls := event.Message.ToolCalls()
	var typed map[string]*Event
	if len(calls) > 1 || calls[0].ID != event.Tool.ID {
		typed = batchSiblings(event, events[index+1:])
	}
	for ordinal, call := range calls {
		var fact *Event
		switch {
		case ordinal == 0 && event.Tool.ID == call.ID:
			fact = CloneEvent(event)
		case typed[call.ID] != nil:
			record := typed[call.ID]
			siblings[record] = true
			fact = CloneEvent(record)
		default:
			if event.Tool.Execution.ItemID != "" {
				return fmt.Errorf("incomplete schema-3 tool batch %q at seq %d: missing call %q (index %d)", batch, event.Seq, call.ID, ordinal)
			}
			var err error
			fact, err = legacyCall(event, call)
			if err != nil {
				return fmt.Errorf("legacy tool batch %q at seq %d, call %q: %w", batch, event.Seq, call.ID, err)
			}
		}
		if fact.Tool.Execution.ItemID == "" {
			fact.Tool.Execution = tool.InvocationContext{SessionID: event.SessionID, TurnID: turnOf(event), ItemID: fmt.Sprintf("legacy:%s:%d", batch, ordinal)}
		}
		if ordinal == 0 && fact.Message == nil {
			message := model.CloneMessage(*event.Message)
			fact.Message, fact.MessageID = &message, event.MessageID
		}
		fact.Tool.BatchID = batch
		if err := p.addCall(fact, index); err != nil {
			return err
		}
	}
	return nil
}

// Index contiguous typed siblings once. An explicit different batch or
// Turn is a boundary even if the provider reused a call ID.
func batchSiblings(event *Event, following []*Event) map[string]*Event {
	typed := make(map[string]*Event)
	batch, turn := event.Tool.BatchID, turnOf(event)
	for _, next := range following {
		if next == nil {
			continue
		}
		if next.Type != EventTypeToolCall || next.Message != nil || !IsMainInvocationVisibleEvent(next) {
			break
		}
		if next.Tool == nil {
			continue
		}
		if batch != "" && next.Tool.BatchID != "" && batch != next.Tool.BatchID ||
			turn != "" && turnOf(next) != "" && turn != turnOf(next) {
			break
		}
		if typed[next.Tool.ID] == nil {
			typed[next.Tool.ID] = next
		}
	}
	return typed
}

// A pre-schema-3 message may be the only surviving record of a sibling.
// Remove the complete envelope before cloning the individual fact.
func legacyCall(event *Event, call model.ToolCall) (*Event, error) {
	input := map[string]any{}
	decoder := json.NewDecoder(strings.NewReader(call.Args))
	decoder.UseNumber()
	if err := decoder.Decode(&input); err != nil {
		return nil, err
	}
	base := *event
	base.Message, base.Tool = nil, nil
	fact := CloneEvent(&base)
	fact.Tool = &EventTool{ID: call.ID, Name: call.Name, Input: input}
	return fact, nil
}

func turnOf(event *Event) string {
	if event.Scope != nil {
		return event.Scope.TurnID
	}
	return ""
}

// OrderToolFacts places late results next to their original model batch without
// changing durable sequence or checkpoint coverage. Orphans in a compacted raw
// tail do not reintroduce already covered calls.
func OrderToolFacts(events []*Event) ([]*Event, error) {
	events = toolPairInputs(events)
	p, err := pairToolFacts(events)
	if err != nil {
		return nil, err
	}
	first := make(map[string]int)
	groups := make(map[int][]ToolPair)
	for n, pair := range p.pairs {
		if !IsMainInvocationVisibleEvent(pair.Call) {
			continue
		}
		pos, seen := first[pair.BatchID]
		if !seen {
			pos = p.sources[n]
			first[pair.BatchID] = pos
		}
		groups[pos] = append(groups[pos], pair)
	}
	emitted := make(map[*Event]bool)
	out := make([]*Event, 0, len(events))
	for index, event := range events {
		if event == nil {
			continue
		}
		if (event.Type != EventTypeToolCall && event.Type != EventTypeToolResult) || !IsMainInvocationVisibleEvent(event) {
			out = append(out, event)
			continue
		}
		// Keep the original assistant message and all siblings before any
		// result. A grouped legacy outcome appears once, in its own part order.
		group := groups[index]
		for _, pair := range group {
			out = append(out, pair.Call)
		}
		for _, pair := range group {
			if pair.Result != nil && !emitted[pair.Result] {
				emitted[pair.Result] = true
				out = append(out, pair.Result)
			}
		}
	}
	return out, nil
}

// Older envelopes may carry only model parts. Copy the slice only when
// filling in an absent typed identity, without modifying the caller's event.
func toolPairInputs(events []*Event) []*Event {
	var out []*Event
	for index, event := range events {
		if event == nil || event.Tool != nil || event.Message == nil {
			continue
		}
		var fact *EventTool
		kind := event.Type
		switch kind {
		case EventTypeAssistant, EventTypeToolCall:
			for _, part := range event.Message.Parts {
				if call := part.ToolUse; call != nil {
					fact = &EventTool{ID: call.ID, Name: call.Name}
					kind = EventTypeToolCall
					break
				}
			}
		case EventTypeToolResult:
			if event.Message.ToolResultCount() == 1 {
				for _, part := range event.Message.Parts {
					if result := part.ToolResult; result != nil {
						fact = &EventTool{ID: result.ToolUseID, Name: result.Name}
						break
					}
				}
			}
		}
		if fact != nil {
			if out == nil {
				out = slices.Clone(events)
			}
			out[index] = CloneEvent(event)
			out[index].Type, out[index].Tool = kind, fact
		}
	}
	if out == nil {
		return events
	}
	return out
}
