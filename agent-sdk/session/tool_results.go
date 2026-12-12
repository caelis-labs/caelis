package session

import "fmt"

func (p *toolPairing) matchResult(event *Event) error {
	if isLegacyResultBatch(event) {
		return p.matchLegacyBatch(event)
	}
	if event.Tool == nil {
		return nil
	}
	key := event.Tool.Execution
	if key.ItemID == "" {
		n, err := p.legacyResultIndex(event, event.Tool.ID)
		if n >= 0 {
			p.pairs[n].Result = event
		}
		return err
	}
	n, ok := p.byExecution[key]
	if !ok {
		return nil // The call may already be covered by a checkpoint.
	}
	pair := &p.pairs[n]
	if pair.Call.Tool.ID != event.Tool.ID || pair.Call.Tool.Name != event.Tool.Name {
		return fmt.Errorf("tool result identity differs for occurrence %q (call %q, result %q at seq %d)", key.ItemID, pair.Call.ID, event.ID, event.Seq)
	}
	if prior := pair.Result; prior != nil {
		// Older repair passes overlooked message-only result batches.
		// Prefer the earlier durable outcome to their interruption marker.
		if isLegacyResultBatch(prior) && event.Tool.ErrorCode == "execution_interrupted" && event.Tool.Outcome == ToolOutcomeUnknown &&
			event.ID == "interrupted:"+key.TurnID+":"+key.ItemID && event.IdempotencyKey == event.ID {
			return nil
		}
		return fmt.Errorf("multiple results for occurrence %q (events %q and %q at seq %d)", key.ItemID, prior.ID, event.ID, event.Seq)
	}
	pair.Result = event
	return nil
}

// A pre-occurrence model envelope may represent several outcomes in one
// message, with an optional typed fact for one member. Preserve its part order.
func isLegacyResultBatch(event *Event) bool {
	return (event.Tool == nil || event.Tool.Execution.ItemID == "") && event.Message != nil &&
		event.Message.ToolResultCount() > 1 && IsMainInvocationVisibleEvent(event)
}

func (p *toolPairing) matchLegacyBatch(event *Event) error {
	var batch string
	var matched, count int
	for _, part := range event.Message.Parts {
		result := part.ToolResult
		if result == nil {
			continue
		}
		count++
		index, err := p.legacyResultIndex(event, result.ToolUseID)
		if err != nil {
			return err
		}
		if index < 0 {
			continue
		}
		pair := &p.pairs[index]
		if matched > 0 && batch != pair.BatchID {
			return fmt.Errorf("legacy result message %q crosses tool batches", event.ID)
		}
		batch = pair.BatchID
		pair.Result = event
		matched++
	}
	if matched > 0 && matched != count {
		return fmt.Errorf("legacy result message %q only partially matches its tool batch", event.ID)
	}
	return nil
}

type legacyCallKey struct {
	turn, id, parent string
	nested           bool
}

func legacyKey(event *Event, id string) legacyCallKey {
	key := legacyCallKey{turn: turnOf(event), id: id}
	if event.Tool != nil && event.Tool.Parent != nil {
		key.nested, key.parent = true, event.Tool.Parent.CallID
	}
	return key
}

// Build this secondary index only for histories with pre-occurrence results.
// Sequence and settlement still decide eligibility within the exact scope.
func (p *toolPairing) legacyResultIndex(event *Event, id string) (int, error) {
	if p.byLegacyCall == nil {
		p.byLegacyCall = make(map[legacyCallKey][]int, len(p.pairs))
		for n, pair := range p.pairs {
			key := legacyKey(pair.Call, pair.Call.Tool.ID)
			p.byLegacyCall[key] = append(p.byLegacyCall[key], n)
		}
	}
	index := -1
	for _, n := range p.byLegacyCall[legacyKey(event, id)] {
		pair := p.pairs[n]
		if pair.Result != nil || event.Seq > 0 && pair.Call.Seq > event.Seq {
			continue
		}
		if index >= 0 {
			return -1, fmt.Errorf("ambiguous legacy tool result %q in Turn %q at seq %d", id, turnOf(event), event.Seq)
		}
		index = n
	}
	return index, nil
}
