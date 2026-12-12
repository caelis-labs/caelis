package inmemory

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/storetx"
)

// Config defines one in-memory session store and service instance.
type Config struct {
	SessionIDGenerator func() string
	EventIDGenerator   func() string
	Clock              func() time.Time
}

// Store is the in-memory implementation of session.Service.
type Store struct {
	mu                 sync.RWMutex
	sessionIDGenerator func() string
	eventIDGenerator   func() string
	now                func() time.Time
	sessions           map[string]*record
}

var _ session.ApprovalRecoveryService = (*Store)(nil)

// NewStore constructs one new in-memory session store.
func NewStore(cfg Config) *Store {
	store := &Store{
		sessionIDGenerator: cfg.SessionIDGenerator,
		eventIDGenerator:   cfg.EventIDGenerator,
		now:                cfg.Clock,
		sessions:           map[string]*record{},
	}
	if store.now == nil {
		store.now = time.Now
	}
	return store
}

// NewStoreWithPriorHostFences constructs a Store plus a distinct privileged
// capability for replacing fences left by a previous product Host. The Store
// itself does not implement session.PriorHostFenceService.
func NewStoreWithPriorHostFences(
	cfg Config,
	authorize func(context.Context) (release func(), ok bool),
) (*Store, session.PriorHostFenceService) {
	store := NewStore(cfg)
	return store, priorHostFenceService{store: store, authorize: authorize}
}

func (s *Store) StartSession(
	_ context.Context,
	req session.StartSessionRequest,
) (session.Session, error) {
	ref, err := storetx.StartRef(req, s.sessionIDGenerator, "session")
	if err != nil {
		return session.Session{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, occupied := s.sessions[ref.SessionID]; occupied {
		if !storetx.MatchesRef(existing.session.SessionRef, ref) || !session.EqualExecutionConfig(existing.session.ExecutionConfig, req.ExecutionConfig) {
			return session.Session{}, session.ErrInvalidSession
		}
		return existing.cloneSession(), nil
	}

	createdSession := storetx.NewSession(ref, req, s.now())
	s.sessions[ref.SessionID] = &record{
		session: createdSession,
		state:   map[string]any{},
	}
	return session.CloneSession(createdSession), nil
}

func (s *Store) Session(
	_ context.Context,
	ref session.SessionRef,
) (session.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.lookupLocked(ref)
	if !ok {
		return session.Session{}, session.ErrSessionNotFound
	}
	return record.cloneSession(), nil
}

func (s *Store) ListSessions(
	_ context.Context,
	req session.ListSessionsRequest,
) (session.SessionList, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows := make([]session.SessionSummary, 0, len(s.sessions))
	included, excluded := make(map[string]bool, len(req.IncludeIDs)), make(map[string]bool, len(req.ExcludeIDs))
	for _, id := range req.IncludeIDs {
		included[id] = true
	}
	for _, id := range req.ExcludeIDs {
		excluded[id] = true
	}
	for _, record := range s.sessions {
		if id := record.session.SessionID; excluded[id] || len(included) != 0 && !included[id] {
			continue
		}
		if req.AppName != "" && record.session.AppName != strings.TrimSpace(req.AppName) {
			continue
		}
		if req.UserID != "" && record.session.UserID != strings.TrimSpace(req.UserID) {
			continue
		}
		if req.WorkspaceKey != "" && record.session.WorkspaceKey != strings.TrimSpace(req.WorkspaceKey) {
			continue
		}
		if strings.TrimSpace(req.CWD) != "" && sdkctx.CompareCWD(record.session.CWD, req.CWD) != 0 {
			continue
		}
		rows = append(rows, session.SessionSummary{
			SessionRef: record.session.SessionRef,
			CWD:        record.session.CWD,
			Title:      record.session.Title,
			Metadata:   session.CloneState(record.session.Metadata),
			UpdatedAt:  record.session.UpdatedAt,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].UpdatedAt.Equal(rows[j].UpdatedAt) {
			return rows[i].UpdatedAt.After(rows[j].UpdatedAt)
		}
		return rows[i].SessionID < rows[j].SessionID
	})
	if encoded := strings.TrimSpace(req.Cursor); encoded != "" {
		cursor, err := session.DecodeSessionListCursor(encoded)
		if err != nil {
			return session.SessionList{}, err
		}
		start := sort.Search(len(rows), func(i int) bool {
			return rows[i].UpdatedAt.Before(cursor.UpdatedAt) ||
				(rows[i].UpdatedAt.Equal(cursor.UpdatedAt) && rows[i].SessionID > cursor.SessionID)
		})
		rows = rows[start:]
	}
	hasMore := req.Limit > 0 && len(rows) > req.Limit
	if hasMore {
		rows = rows[:req.Limit]
	}
	nextCursor := ""
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		var err error
		nextCursor, err = session.EncodeSessionListCursor(session.SessionListCursor{UpdatedAt: last.UpdatedAt, SessionID: last.SessionID})
		if err != nil {
			return session.SessionList{}, err
		}
	}
	return session.SessionList{Sessions: session.CloneSessionSummaries(rows), NextCursor: nextCursor}, nil
}

func (s *Store) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	if req.Event == nil {
		return nil, session.ErrInvalidEvent
	}
	events, err := s.AppendEvents(ctx, session.AppendEventsRequest{
		SessionRef: req.SessionRef, ExpectedRevision: req.ExpectedRevision,
		MutationGuard: req.MutationGuard, Events: []*session.Event{req.Event},
	})
	if err != nil {
		return nil, err
	}
	return events[0], nil
}

// SettlePendingApproval appends one approval settlement only while the exact
// request observed by recovery remains pending at the expected revision.
func (s *Store) SettlePendingApproval(
	_ context.Context,
	req session.SettlePendingApprovalRequest,
) error {
	if err := session.ValidateSettlePendingApprovalRequest(req); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return session.ErrSessionNotFound
	}
	current := session.PendingApprovalEvent(record.events, req.ApprovalRequestID)
	if !session.PendingApprovalMatches(current, req) {
		return nil
	}
	if err := record.authorizeMutation(req.MutationGuard); err != nil {
		return err
	}
	if err := session.CheckExpectedRevision(record.session, req.ExpectedRevision); err != nil {
		return err
	}
	tx, err := s.prepareAppendTransactionForRecord(record, session.PrepareAppendTransactionRequest{
		Events: []*session.Event{req.Settlement}, ExpectedRevision: req.ExpectedRevision,
	})
	if err != nil {
		return err
	}
	s.applyAppendTransactionToRecord(record, tx)
	return nil
}

func (s *Store) prepareAppendTransactionForRecord(record *record, req session.PrepareAppendTransactionRequest) (session.PreparedAppendTransaction, error) {
	id := strings.TrimSpace(req.TransactionID)
	req.Session, req.State, req.Now = record.session, record.state, s.now()
	req.AppliedTransactionDigest, req.TransactionApplied = record.appliedTransactionDigests[id]
	req.ExistingEvents = record.index.Matches(req.Events)
	req.AllocateEventID = record.index.Allocator(s.eventIDGenerator)
	req.LastSeq = record.index.LastSeq
	return session.PrepareAppendTransaction(req)
}

func (s *Store) applyAppendTransactionToRecord(record *record, tx session.PreparedAppendTransaction) {
	if record == nil || !tx.Changed {
		return
	}
	record.session = session.CloneSession(tx.Session)
	record.state = storetx.MutableState(tx.State)
	record.events = append(record.events, tx.Prepared.Persisted...)
	for _, event := range tx.Prepared.Persisted {
		record.index.Add(event, event)
	}
	if tx.RecordTransaction {
		if record.appliedTransactionDigests == nil {
			record.appliedTransactionDigests = map[string]string{}
		}
		record.appliedTransactionDigests[tx.TransactionID] = tx.TransactionDigest
	}
}

func (s *Store) AppendEvents(ctx context.Context, req session.AppendEventsRequest) ([]*session.Event, error) {
	return s.AppendEventsAndUpdateState(ctx, session.AppendEventsAndUpdateStateRequest{
		SessionRef: req.SessionRef, ExpectedRevision: req.ExpectedRevision,
		MutationGuard: req.MutationGuard, Events: req.Events,
	})
}

func (s *Store) AppendEventsAndUpdateState(ctx context.Context, req session.AppendEventsAndUpdateStateRequest) ([]*session.Event, error) {
	if len(req.Events) == 0 && req.UpdateState == nil {
		return nil, nil
	}
	return storetx.BatchResult(s.commitAppend(ctx, storetx.Batch(req)))
}

func (s *Store) commitAppend(_ context.Context, req storetx.Request) (session.PreparedAppendTransaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.lookupLocked(req.Ref)
	if !ok {
		return session.PreparedAppendTransaction{}, session.ErrSessionNotFound
	}
	if err := record.authorizeMutation(req.Guard); err != nil {
		return session.PreparedAppendTransaction{}, err
	}
	tx, err := s.prepareAppendTransactionForRecord(record, req.Changes)
	if err != nil {
		return session.PreparedAppendTransaction{}, err
	}
	s.applyAppendTransactionToRecord(record, tx)
	return tx, nil
}

func (s *Store) Events(
	_ context.Context,
	req session.EventsRequest,
) ([]*session.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return nil, session.ErrSessionNotFound
	}
	return session.FilterEvents(record.events, req.Limit, req.IncludeTransient), nil
}

// EventsPage returns one bounded forward sequence page.
func (s *Store) EventsPage(
	_ context.Context,
	req session.EventPageRequest,
) (session.EventPage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return session.EventPage{}, session.ErrSessionNotFound
	}
	// The in-memory log contains every durable event, with consecutive
	// sequences starting at one. Visibility filtering happens after the seek.
	start := min(req.AfterSeq, uint64(len(record.events)))
	return session.PageEvents(record.events[start:], req), nil
}

// EventCheckpoint returns one Session/event high-water cut under the Store
// read lock without cloning the complete event history.
func (s *Store) EventCheckpoint(
	_ context.Context,
	ref session.SessionRef,
) (session.EventCheckpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.lookupLocked(ref)
	if !ok {
		return session.EventCheckpoint{}, session.ErrSessionNotFound
	}
	out := session.EventCheckpoint{Session: record.cloneSession()}
	for index := len(record.events) - 1; index >= 0; index-- {
		event := record.events[index]
		if event == nil || session.IsTransient(event) {
			continue
		}
		if out.ThroughSeq == 0 {
			out.ThroughSeq = event.Seq
		}
		if session.IsClientReplayEvent(event) {
			out.LastClientReplayEvent = session.CloneEvent(event)
			break
		}
	}
	return out, nil
}

func (s *Store) BindController(
	_ context.Context,
	req session.BindControllerRequest,
) (session.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return session.Session{}, session.ErrSessionNotFound
	}
	if err := record.authorizeMutation(req.MutationGuard); err != nil {
		return session.Session{}, err
	}
	record.session.Controller = session.CloneControllerBinding(req.Binding)
	record.session.Revision++
	record.session.UpdatedAt = s.now()
	return record.cloneSession(), nil
}

func (s *Store) BindControllerWithEvent(ctx context.Context, req session.BindControllerWithEventRequest) (session.Session, *session.Event, error) {
	tx, err := s.commitAppend(ctx, storetx.BindController(req))
	if err != nil {
		return session.Session{}, nil, err
	}
	return session.CloneSession(tx.Session), tx.Prepared.Events[0], nil
}

func (s *Store) updateParticipant(
	_ context.Context,
	ref session.SessionRef,
	guard session.MutationGuard,
	expectedRevision *uint64,
	mutate func(*session.Session) (bool, error),
) (session.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.lookupLocked(ref)
	if !ok {
		return session.Session{}, session.ErrSessionNotFound
	}
	if err := record.authorizeMutation(guard); err != nil {
		return session.Session{}, err
	}
	if err := session.CheckExpectedRevision(record.session, expectedRevision); err != nil {
		return session.Session{}, err
	}
	changed, err := mutate(&record.session)
	if err != nil {
		return session.Session{}, err
	}
	if changed {
		record.session.Revision++
		record.session.UpdatedAt = s.now()
	}
	return record.cloneSession(), nil
}

func (s *Store) PutParticipant(ctx context.Context, req session.PutParticipantRequest) (session.Session, error) {
	return s.updateParticipant(ctx, req.SessionRef, req.MutationGuard, req.ExpectedRevision, func(active *session.Session) (bool, error) {
		return session.PutParticipantBindingWithDelegation(active, req.Binding, req.ExpectedDelegationID)
	})
}

func (s *Store) PutParticipantWithEvent(ctx context.Context, req session.PutParticipantWithEventRequest) (session.Session, *session.Event, error) {
	return storetx.ParticipantResult(s.commitAppend(ctx, storetx.PutParticipant(req)))
}

func (s *Store) RemoveParticipant(ctx context.Context, req session.RemoveParticipantRequest) (session.Session, error) {
	return s.updateParticipant(ctx, req.SessionRef, req.MutationGuard, req.ExpectedRevision, func(active *session.Session) (bool, error) {
		return session.RemoveParticipantBindingWithDelegation(active, req.ParticipantID, req.ExpectedDelegationID)
	})
}

func (s *Store) RemoveParticipantWithEvent(ctx context.Context, req session.RemoveParticipantWithEventRequest) (session.Session, *session.Event, error) {
	return storetx.ParticipantResult(s.commitAppend(ctx, storetx.RemoveParticipant(req)))
}

func (s *Store) SnapshotState(
	_ context.Context,
	ref session.SessionRef,
) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	record, ok := s.lookupLocked(ref)
	if !ok {
		return nil, session.ErrSessionNotFound
	}
	return storetx.MutableState(record.state), nil
}

func (s *Store) UpdateState(
	_ context.Context,
	req session.UpdateStateRequest,
) (session.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return session.Session{}, session.ErrSessionNotFound
	}
	if err := record.authorizeMutation(req.MutationGuard); err != nil {
		return session.Session{}, err
	}
	if err := session.CheckExpectedRevision(record.session, req.ExpectedRevision); err != nil {
		return session.Session{}, err
	}
	if req.Update == nil {
		return record.cloneSession(), nil
	}
	next, err := req.Update(storetx.MutableState(record.state))
	if err != nil {
		return session.Session{}, err
	}
	if err := session.ValidateState(next); err != nil {
		return session.Session{}, err
	}
	record.state = storetx.MutableState(next)
	record.session.Revision++
	record.session.UpdatedAt = s.now()
	return record.cloneSession(), nil
}

func (s *Store) LoadSession(
	_ context.Context,
	req session.LoadSessionRequest,
) (session.LoadedSession, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.lookupLocked(req.SessionRef)
	if !ok {
		return session.LoadedSession{}, session.ErrSessionNotFound
	}
	return session.LoadedSession{
		Session: record.cloneSession(),
		Events:  session.FilterEvents(record.events, req.Limit, req.IncludeTransient),
		State:   storetx.MutableState(record.state),
	}, nil
}

// PendingApprovals returns durable permission requests without a later
// settlement across the in-memory Store.
func (s *Store) PendingApprovals(ctx context.Context) ([]session.PendingApproval, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]session.PendingApproval, 0)
	for _, record := range s.sessions {
		pending := map[string]*session.Event{}
		session.ApplyPendingApprovalEvents(pending, record.events)
		out = append(out, storetx.PendingApprovals(record.session, pending)...)
	}
	// Keep the request-ID order within each Session.
	slices.SortStableFunc(out, func(a, b session.PendingApproval) int {
		return strings.Compare(a.SessionRef.SessionID, b.SessionRef.SessionID)
	})
	return out, nil
}

type record struct {
	idle                      session.IdleCompactionState
	session                   session.Session
	events                    []*session.Event
	index                     storetx.Index[*session.Event]
	state                     map[string]any
	appliedTransactionDigests map[string]string
	fence                     session.SessionFence
	fenceEpoch                uint64
}

func (r *record) cloneSession() session.Session {
	return session.CloneSession(r.session)
}

func (s *Store) lookupLocked(ref session.SessionRef) (*record, bool) {
	normalized := session.NormalizeSessionRef(ref)
	record, ok := s.sessions[normalized.SessionID]
	if !ok || !storetx.MatchesRef(record.session.SessionRef, normalized) {
		return nil, false
	}
	return record, true
}
