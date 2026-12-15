package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// EventIDAllocator assigns a durable ID. It must avoid the IDs reserved in
// existingIDs and any committed IDs the store omitted from the request.
// PrepareEventsForAppend reserves the assigned ID for later events in the batch.
type EventIDAllocator func(event *Event, existingIDs map[string]struct{})

// PrepareEventsForAppendRequest describes one backend-independent event append
// preparation pass. Stores still own the commit primitive and ID allocation.
type PrepareEventsForAppendRequest struct {
	SessionID       string
	Events          []*Event
	ExistingEvents  []*Event
	ExistingIDs     map[string]struct{}
	LastSeq         uint64
	Now             time.Time
	AllocateEventID EventIDAllocator
}

// PreparedAppendEvents is the normalized append plan shared by session stores.
// Events contains one independent result per input, including retries.
// Persisted contains separate copies of the new durable records for the store.
type PreparedAppendEvents struct {
	Events    []*Event
	Persisted []*Event
	UpdatedAt time.Time
	Title     string
}

// AppendSessionMutation applies a backend-independent session mutation inside
// the same append transaction after events are prepared and before state update.
type AppendSessionMutation func(*Session, PreparedAppendEvents) (bool, error)

// AppendStateUpdate computes the next session state from prepared events and
// the current state snapshot.
type AppendStateUpdate func([]*Event, map[string]any) (map[string]any, error)

// PrepareAppendTransactionRequest describes one backend-independent append
// transaction. ExistingEvents must cover every potential match by event ID or
// idempotency key. Stores commit the returned session, state and persisted
// events with their own IO primitive.
type PrepareAppendTransactionRequest struct {
	Session                  Session
	State                    map[string]any
	Events                   []*Event
	ExistingEvents           []*Event
	ExistingIDs              map[string]struct{}
	ExpectedRevision         *uint64
	TransactionID            string
	MutationDigest           string
	TransactionApplied       bool
	AppliedTransactionDigest string
	LastSeq                  uint64
	Now                      time.Time
	AllocateEventID          EventIDAllocator
	MutateSession            AppendSessionMutation
	UpdateState              AppendStateUpdate
}

// PreparedAppendTransaction is the normalized mutation plan for one store
// append transaction.
type PreparedAppendTransaction struct {
	Session       Session
	State         map[string]any
	Prepared      PreparedAppendEvents
	Changed       bool
	TransactionID string
	// TransactionDigest identifies a named transaction. Ordinary event
	// appends use only their event identities and leave this empty.
	TransactionDigest string
	RecordTransaction bool
}

// PrepareEventsForAppend canonicalizes and validates one append batch before
// any backend mutates durable state.
func PrepareEventsForAppend(req PrepareEventsForAppendRequest) (PreparedAppendEvents, error) {
	if len(req.Events) == 0 {
		return PreparedAppendEvents{}, nil
	}
	existingIDs := cloneEventIDSet(req.ExistingIDs)
	existingEvents := make(map[string]*Event, len(req.ExistingEvents))
	existingKeys := make(map[string]*Event, len(req.ExistingEvents))
	remember := func(event *Event) {
		if id := strings.TrimSpace(event.ID); id != "" {
			existingIDs[id] = struct{}{}
			existingEvents[id] = event
		}
		if key := strings.TrimSpace(event.IdempotencyKey); key != "" {
			existingKeys[key] = event
		}
	}
	for _, event := range req.ExistingEvents {
		if event != nil {
			remember(migratedEventForIndex(event))
		}
	}
	nextSeq := req.LastSeq
	prepared := make([]*Event, 0, len(req.Events))
	persisted := make([]*Event, 0, len(req.Events))
	var updatedAt time.Time
	var title string
	for _, event := range req.Events {
		normalized := CanonicalizeEvent(event)
		if normalized == nil {
			return PreparedAppendEvents{}, ErrInvalidEvent
		}
		stampCurrentEventSchemas(normalized)
		migrated, err := MigrateEvent(*normalized)
		if err != nil {
			return PreparedAppendEvents{}, err
		}
		normalized = &migrated
		normalized.SessionID = req.SessionID
		if normalized.Time.IsZero() {
			normalized.Time = req.Now
		}
		if normalized.Type == "" {
			normalized.Type = EventTypeOf(normalized)
		}
		if normalized.Visibility == "" {
			normalized.Visibility = VisibilityCanonical
		}
		if err := ValidateDurableCoreEvent(normalized); err != nil {
			return PreparedAppendEvents{}, err
		}
		if !IsTransient(normalized) {
			id := strings.TrimSpace(normalized.ID)
			key := strings.TrimSpace(normalized.IdempotencyKey)
			prior := existingEvents[id]
			if prior == nil && key != "" {
				prior = existingKeys[key]
			}
			if prior != nil {
				if !sameIdempotentEvent(prior, normalized) {
					return PreparedAppendEvents{}, &EventConflictError{SessionID: req.SessionID, EventID: id, IdempotencyKey: key}
				}
				prepared = append(prepared, prior)
				continue
			}
			if req.AllocateEventID != nil {
				req.AllocateEventID(normalized, existingIDs)
			}
			nextSeq++
			normalized.Seq = nextSeq
			remember(normalized)
			persisted = append(persisted, normalized)
			updatedAt = normalized.Time
			if title == "" {
				title = GeneratedSessionTitle(normalized)
			}
		}
		prepared = append(prepared, normalized)
	}
	return PreparedAppendEvents{
		Events:    CloneEvents(prepared),
		Persisted: CloneEvents(persisted),
		UpdatedAt: updatedAt,
		Title:     title,
	}, nil
}

// PrepareAppendTransaction canonicalizes events and applies shared session and
// state mutations before any backend commit occurs.
func PrepareAppendTransaction(req PrepareAppendTransactionRequest) (PreparedAppendTransaction, error) {
	if err := ValidateState(req.State); err != nil {
		return PreparedAppendTransaction{}, err
	}
	transactionID := strings.TrimSpace(req.TransactionID)
	if req.UpdateState != nil && transactionID == "" {
		return PreparedAppendTransaction{}, fmt.Errorf("transaction_id is required for compound state mutation: %w", ErrInvalidTransaction)
	}
	mutationDigest := strings.TrimSpace(req.MutationDigest)
	if transactionID != "" && mutationDigest == "" {
		return PreparedAppendTransaction{}, fmt.Errorf("mutation_digest is required for compound state mutation: %w", ErrInvalidTransaction)
	}
	// Only a named transaction can publish or match a transaction digest.
	// Avoid cloning and serializing every full tool result just to discard it.
	var transactionDigest string
	if transactionID != "" || req.TransactionApplied {
		var err error
		transactionDigest, err = appendTransactionDigest(mutationDigest, req.Events)
		if err != nil {
			return PreparedAppendTransaction{}, err
		}
	}
	if req.TransactionApplied {
		if strings.TrimSpace(req.AppliedTransactionDigest) == "" || req.AppliedTransactionDigest != transactionDigest {
			return PreparedAppendTransaction{}, &EventConflictError{SessionID: req.Session.SessionID, IdempotencyKey: "transaction:" + transactionID}
		}
	}
	if !req.TransactionApplied {
		if err := CheckExpectedRevision(req.Session, req.ExpectedRevision); err != nil {
			return PreparedAppendTransaction{}, err
		}
	}
	prepared, err := PrepareEventsForAppend(PrepareEventsForAppendRequest{
		SessionID:       req.Session.SessionID,
		Events:          req.Events,
		ExistingEvents:  req.ExistingEvents,
		ExistingIDs:     req.ExistingIDs,
		LastSeq:         req.LastSeq,
		Now:             req.Now,
		AllocateEventID: req.AllocateEventID,
	})
	if err != nil {
		return PreparedAppendTransaction{}, err
	}
	if req.TransactionApplied {
		if len(prepared.Persisted) > 0 {
			return PreparedAppendTransaction{}, &EventConflictError{SessionID: req.Session.SessionID, IdempotencyKey: "transaction:" + transactionID}
		}
		return PreparedAppendTransaction{
			Session: CloneSession(req.Session), State: CloneState(req.State), Prepared: prepared, TransactionID: transactionID,
			TransactionDigest: transactionDigest,
		}, nil
	}

	nextSession := CloneSession(req.Session)
	nextState := CloneState(req.State)
	if nextState == nil {
		nextState = map[string]any{}
	}
	var changed bool
	if req.MutateSession != nil {
		mutated, err := req.MutateSession(&nextSession, prepared)
		if err != nil {
			return PreparedAppendTransaction{}, err
		}
		changed = changed || mutated
	}
	if ApplyPreparedAppendToSession(&nextSession, prepared) {
		changed = true
	}
	if req.UpdateState != nil && (len(req.Events) == 0 || len(prepared.Persisted) > 0) {
		next, err := req.UpdateState(CloneEvents(prepared.Events), CloneState(nextState))
		if err != nil {
			return PreparedAppendTransaction{}, err
		}
		if err := ValidateState(next); err != nil {
			return PreparedAppendTransaction{}, err
		}
		nextState = CloneState(next)
		if nextState == nil {
			nextState = map[string]any{}
		}
		nextSession.UpdatedAt = req.Now
		changed = true
	}
	recordTransaction := transactionID != ""
	if recordTransaction {
		changed = true
	}
	if changed {
		nextSession.Revision = req.Session.Revision + 1
	}
	return PreparedAppendTransaction{
		Session:           nextSession,
		State:             nextState,
		Prepared:          prepared,
		Changed:           changed,
		TransactionID:     transactionID,
		TransactionDigest: transactionDigest,
		RecordTransaction: recordTransaction,
	}, nil
}

func appendTransactionDigest(mutationDigest string, events []*Event) (string, error) {
	prepared := make([]*Event, 0, len(events))
	for _, event := range events {
		normalized := eventForRetry(event)
		if normalized == nil {
			return "", ErrInvalidEvent
		}
		prepared = append(prepared, normalized)
	}
	raw, err := json.Marshal(struct {
		Mutation string   `json:"mutation"`
		Events   []*Event `json:"events,omitempty"`
	}{Mutation: strings.TrimSpace(mutationDigest), Events: prepared})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// LastEventSeq returns the highest durable sequence in one event set.
func LastEventSeq(events []*Event) uint64 {
	var out uint64
	for index, event := range events {
		if event == nil {
			continue
		}
		seq := event.Seq
		if seq == 0 {
			seq = uint64(index + 1)
		}
		if seq > out {
			out = seq
		}
	}
	return out
}

func migratedEventForIndex(event *Event) *Event {
	migrated, err := MigrateEvent(*event)
	if err != nil {
		return CloneEvent(event)
	}
	return &migrated
}

// Transaction digests and individual retries exclude the same store-assigned
// identity and display fields. The idempotency key remains part of the payload.
func eventForRetry(event *Event) *Event {
	out := CanonicalizeEvent(event)
	if out != nil {
		out.SessionID, out.ID, out.Text = "", "", ""
		out.Seq, out.Time = 0, time.Time{}
	}
	return out
}

func sameIdempotentEvent(existing *Event, retry *Event) bool {
	left := eventForRetry(existing)
	right := eventForRetry(retry)
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if reflect.DeepEqual(left, right) {
		return true
	}
	// Invocation metadata contains typed times and counters in memory.
	// JSONL restores them as strings and numbers. Match the complete durable
	// representation without weakening equality for other event types.
	if IsModelInvocationReceipt(existing) && IsModelInvocationReceipt(retry) {
		a, errA := json.Marshal(left)
		b, errB := json.Marshal(right)
		return errA == nil && errB == nil && bytes.Equal(a, b)
	}
	return sameEventAttachmentBytes(left, right)
}

// ApplyPreparedAppendToSession applies title and UpdatedAt changes implied by
// one prepared append batch. It returns true when the session changed.
func ApplyPreparedAppendToSession(activeSession *Session, prepared PreparedAppendEvents) bool {
	if activeSession == nil || len(prepared.Persisted) == 0 {
		return false
	}
	activeSession.UpdatedAt = prepared.UpdatedAt
	if activeSession.Title == "" && prepared.Title != "" {
		activeSession.Title = prepared.Title
	}
	return true
}

func cloneEventIDSet(in map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for id := range in {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			out[trimmed] = struct{}{}
		}
	}
	return out
}

// GeneratedSessionTitle returns the bounded, Unicode-safe Session title
// derived from one canonical visible user event.
func GeneratedSessionTitle(event *Event) string {
	if event == nil || EventTypeOf(event) != EventTypeUser || titleHiddenEvent(event) {
		return ""
	}
	message, ok := ModelMessageOf(event)
	if !ok || message.Role != model.RoleUser {
		return ""
	}
	return truncateGeneratedSessionTitle(EventDisplayText(event))
}

func titleHiddenEvent(event *Event) bool {
	if event == nil {
		return false
	}
	if hiddenTranscriptMeta(event.Meta["hidden_from_transcript"]) {
		return true
	}
	return event.Meta["source"] == "plugin_hook"
}

func hiddenTranscriptMeta(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true")
	default:
		return false
	}
}

func truncateGeneratedSessionTitle(text string) string {
	const maxTitleRunes = 80

	title := strings.TrimSpace(text)
	runeCount := 0
	for index := range title {
		if runeCount == maxTitleRunes {
			title = title[:index]
			break
		}
		runeCount++
	}
	if !utf8.ValidString(title) {
		return strings.ToValidUTF8(title, "\uFFFD")
	}
	return title
}
