package session

import (
	"context"
	"slices"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// CompactionAttemptResult is the terminal accounting payload recorded by
// historical v2 pending compaction receipt records.
type CompactionAttemptResult struct {
	Usage      model.Usage
	Outcome    string
	FinishedAt time.Time
}

// CompactionAttemptRecord is backend-private pending accounting state retained
// so Host startup can settle pre-upgrade compaction receipts into journal events.
type CompactionAttemptRecord struct {
	Invocation  model.Invocation         `json:"invocation"`
	TurnID      string                   `json:"turn_id"`
	JobID       string                   `json:"job_id"`
	HostID      string                   `json:"host_id"`
	ClaimDigest string                   `json:"claim_digest"`
	Result      *CompactionAttemptResult `json:"result,omitempty"`
}

// CloneIdleCompactionState detaches mutable pending records for a transaction.
func CloneIdleCompactionState(state IdleCompactionState) IdleCompactionState {
	out := state
	if state.Window != nil {
		w := *state.Window
		out.Window = &w
	}
	if state.Attempts != nil {
		out.Attempts = make(map[string]*CompactionAttemptRecord, len(state.Attempts))
		for id, p := range state.Attempts {
			r := *p
			if p.Result != nil {
				v := *p.Result
				r.Result = &v
			}
			out.Attempts[id] = &r
		}
	}
	return out
}

// PriorHostCompactionReceiptRecovery is a separately authorized product-Host
// capability. Ordinary Stores cannot declare an old owner dead. Recovery
// journals sealed results, or explicit unknown outcomes after a prior Host
// stopped before staging; it never replays provider requests.
type PriorHostCompactionReceiptRecovery interface {
	RecoverCompactionReceipts(context.Context, SessionRef, string) error
}

// RecoverReceipts builds fixed receipts under proven exclusive Host ownership.
// Unsealed records from the current live Host remain pending.
func (s *IdleCompactionState) RecoverReceipts(currentHost string, ref SessionRef, now time.Time) []*Event {
	var events []*Event
	if s.Window != nil && !s.Window.Revoked && s.Window.Source.HostID != currentHost {
		s.Invalidate()
	}
	ids := make([]string, 0, len(s.Attempts))
	for id := range s.Attempts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		record := s.Attempts[id]
		if record.Result == nil && record.HostID == currentHost {
			continue
		}
		in := record.Invocation
		if record.Result != nil {
			in.Usage = record.Result.Usage
			in.Outcome = record.Result.Outcome
			in.FinishedAt = record.Result.FinishedAt
		} else {
			in.Outcome = "unknown"
			in.FinishedAt = now
			if in.FinishedAt.Before(in.StartedAt) {
				in.FinishedAt = in.StartedAt
			}
		}
		event := idleAttemptReceipt(in, record, ref)
		events = append(events, event)
		delete(s.Attempts, id)
	}
	return events
}

func idleAttemptReceipt(in model.Invocation, record *CompactionAttemptRecord, ref SessionRef) *Event {
	event := NewModelInvocationReceipt(in, "compaction")
	event.SessionID = ref.SessionID
	event.Time = in.FinishedAt
	sdk := event.Meta["caelis"].(map[string]any)["sdk"].(map[string]any)
	sdk["job_id"] = record.JobID
	sdk["source_turn_id"] = record.TurnID
	return event
}
