package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// IdleCompactionCoverage records the persisted coverage proof format used by
// historical v2 rollout documents. Retained read/recovery-only until the v2
// rollout schema retires.
type IdleCompactionCoverage struct {
	Revision   int    `json:"revision"`
	EventCount int    `json:"event_count"`
	EndSeq     uint64 `json:"end_seq"`
	EndID      string `json:"end_id"`
}

// IdleCompactionSource records the persisted source metadata used by
// historical v2 rollout documents. Retained read/recovery-only until the v2
// rollout schema retires.
type IdleCompactionSource struct {
	JobID        string                 `json:"job_id"`
	HostID       string                 `json:"host_id"`
	ActivationID string                 `json:"activation_id"`
	TurnID       string                 `json:"turn_id"`
	Stamp        string                 `json:"stamp"`
	ThroughSeq   uint64                 `json:"through_seq"`
	Coverage     IdleCompactionCoverage `json:"coverage"`
}

// IdleCompactionState is backend-private durable state retained for v2 rollout
// compatibility and prior-Host compaction receipt recovery. No new idle windows
// or attempt reservations are issued; remove when v2 rollout compatibility retires.
type IdleCompactionState struct {
	Epoch    uint64                              `json:"epoch,omitempty"`
	Window   *IdleCompactionWindowRecord         `json:"window,omitempty"`
	Attempts map[string]*CompactionAttemptRecord `json:"attempts,omitempty"`
}

// IdleCompactionWindowRecord stores historical v2 idle-window metadata.
type IdleCompactionWindowRecord struct {
	Source         IdleCompactionSource `json:"source"`
	Epoch          uint64               `json:"epoch"`
	ClaimDigest    string               `json:"claim_digest"`
	ExpiresAt      time.Time            `json:"expires_at"`
	GrantDigest    string               `json:"grant_digest,omitempty"`
	GrantExpiresAt time.Time            `json:"grant_expires_at,omitempty"`
	CandidateHash  string               `json:"candidate_hash,omitempty"`
	CandidateID    string               `json:"candidate_id,omitempty"`
	Consumed       bool                 `json:"consumed,omitempty"`
	Revoked        bool                 `json:"revoked,omitempty"`
}

// Invalidate clears any historical window without dropping pending receipt
// accounting records. Backends that persist conditionally can compare Epoch.
func (s *IdleCompactionState) Invalidate() {
	if s.Window != nil {
		s.Epoch++
		s.Window = nil
	}
}

// CheckpointSourceStamp fingerprints source context, state and configuration.
// Journal-only receipts and display title/revision updates are not model input.
func CheckpointSourceStamp(loaded LoadedSession) (string, error) {
	active := CloneSession(loaded.Session)
	active.Revision = 0
	active.UpdatedAt = time.Time{}
	active.Title = ""
	events := make([]*Event, 0, len(loaded.Events))
	for _, e := range loaded.Events {
		if IsMainInvocationVisibleEvent(e) {
			events = append(events, e)
		}
	}
	raw, err := json.Marshal(struct {
		Session Session
		State   map[string]any
		Events  []*Event
	}{active, loaded.State, events})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
