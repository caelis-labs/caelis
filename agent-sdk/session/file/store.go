package file

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/appendtx"
)

// NewStore constructs one new file-backed session store.
func NewStore(cfg Config) *Store {
	return newStore(cfg)
}

// NewStoreWithPriorHostFences constructs a Store plus a distinct privileged
// capability for replacing fences left by a previous product Host. The Store
// itself does not implement session.PriorHostFenceService.
func NewStoreWithPriorHostFences(
	cfg Config,
	authorize func(context.Context) (release func(), ok bool),
) (*Store, session.PriorHostFenceService) {
	store := newStore(cfg)
	return store, priorHostFenceService{store: store, authorize: authorize}
}

func newStore(cfg Config) *Store {
	store := &Store{
		attachments:        cfg.Attachments,
		rootDir:            strings.TrimSpace(cfg.RootDir),
		sessionIDGenerator: cfg.SessionIDGenerator,
		eventIDGenerator:   cfg.EventIDGenerator,
		clock:              cfg.Clock,
		diagnostics:        cfg.Diagnostics,
		pathCache:          map[string]string{},
		eventPageIndexes:   map[string]*eventPageIndex{},
		eventLogCaches:     map[string]*eventLogCache{},
		eventAppendIndexes: map[string]*eventAppendIndex{},
	}
	store.rootDir = store.normalizedRootDir()
	if store.clock == nil {
		store.clock = time.Now
	}
	return store
}

// withRootLockContext holds the exclusive root lock for a complete recovery
// barrier and operation. Reads may need to finish a committed WAL transaction.
func (s *Store) withRootLockContext(ctx context.Context, fn func() error) error {
	if s == nil || fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root := s.normalizedRootDir()
	lockValue, _ := storeRootLocks.LoadOrStore(root, &storeRootLock{})
	rootLock := lockValue.(*storeRootLock)
	if err := rootLock.mu.LockContext(ctx); err != nil {
		return err
	}
	defer rootLock.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := lockSessionStoreRoot(ctx, root)
	if err != nil {
		return err
	}
	defer func() {
		_ = unlockSessionStoreRoot(file)
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	pending, err := s.transactionRecoveryPending()
	if err != nil {
		return err
	}
	// Scan outstanding transactions once per process/root. Current writers
	// maintain a durable root marker, so subsequent operations pay only one
	// Stat unless a committed WAL was abandoned by a crashed process.
	if !rootLock.recoveryInitialized || pending {
		if err := s.recoverTransactions(ctx); err != nil {
			return err
		}
		rootLock.recoveryInitialized = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func (s *Store) normalizedRootDir() string {
	root := strings.TrimSpace(s.rootDir)
	if root == "" {
		root = filepath.Join(os.TempDir(), "caelis-sdk-sessions")
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return filepath.Clean(root)
}

func (s *Store) StartSession(
	ctx context.Context,
	req session.StartSessionRequest,
) (session.Session, error) {
	if err := session.ValidateMetadata(req.Metadata); err != nil {
		return session.Session{}, err
	}
	if err := sandbox.ValidateExecutionConfig(req.ExecutionConfig); err != nil {
		return session.Session{}, err
	}
	ref := session.NormalizeSessionRef(session.SessionRef{
		AppName:      req.AppName,
		UserID:       req.UserID,
		SessionID:    req.PreferredSessionID,
		WorkspaceKey: req.Workspace.Key,
	})
	if ref.AppName == "" || ref.UserID == "" {
		return session.Session{}, session.ErrInvalidSession
	}
	if ref.SessionID == "" {
		ref.SessionID = s.nextID("session", s.sessionIDGenerator)
	}

	if err := s.mu.LockContext(ctx); err != nil {
		return session.Session{}, err
	}
	defer s.mu.Unlock()

	var out session.Session
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocument(ref.SessionID)
		switch {
		case err == nil:
			if !matchesRef(doc.Session, ref) || !session.EqualExecutionConfig(doc.Session.ExecutionConfig, req.ExecutionConfig) {
				return fmt.Errorf(
					"agent-sdk/session/file: session %q already exists with different identity or execution configuration: %w",
					ref.SessionID,
					session.ErrInvalidSession,
				)
			}
			out = session.CloneSession(doc.Session)
			return nil
		case !errors.Is(err, session.ErrSessionNotFound):
			return err
		}

		now := s.now()
		createdSession := session.Session{
			SessionRef:      ref,
			CWD:             strings.TrimSpace(req.Workspace.CWD),
			ExecutionConfig: sandbox.CloneExecutionConfig(req.ExecutionConfig),
			Title:           strings.TrimSpace(req.Title),
			Metadata:        cloneState(req.Metadata),
			Controller:      session.CloneControllerBinding(req.Controller),
			CreatedAt:       now,
			UpdatedAt:       now,
			Participants:    nil,
		}
		doc = persistedDocument{
			Kind:             documentKind,
			Version:          documentVersion,
			Session:          createdSession,
			State:            map[string]any{},
			PendingApprovals: map[string]*session.Event{},
		}
		out = session.CloneSession(createdSession)
		// Creation has no event payload, but it still needs the same durable
		// document/index recovery boundary as a compound mutation. Otherwise a
		// crash after the document rename can leave a valid Session permanently
		// absent from the only lookup/listing index.
		if err := s.writeRecoverableDocumentTransaction(ctx, doc, nil, nil); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if documentWriteCommitted(err) {
			return out, &session.CommittedError{Err: err}
		}
		return session.Session{}, err
	}
	return out, nil
}

func (s *Store) Session(
	ctx context.Context,
	ref session.SessionRef,
) (session.Session, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.Session{}, err
	}
	defer s.mu.Unlock()

	var out session.Session
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		out = session.CloneSession(doc.Session)
		return nil
	}); err != nil {
		return session.Session{}, err
	}
	return out, nil
}

func (s *Store) ListSessions(
	ctx context.Context,
	req session.ListSessionsRequest,
) (session.SessionList, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.SessionList{}, err
	}
	defer s.mu.Unlock()

	var out session.SessionList
	if err := s.withRootLockContext(ctx, func() error {
		list, err := s.listFromSessionIndex(req)
		if err != nil {
			return err
		}
		out = list
		return nil
	}); err != nil {
		return session.SessionList{}, err
	}
	return out, nil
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

func (s *Store) prepareAppendTransactionForDocument(
	ctx context.Context,
	doc persistedDocument,
	req session.PrepareAppendTransactionRequest,
	prewarm *eventAppendPrewarm,
) (persistedDocument, session.PreparedAppendTransaction, error) {
	knownExistingEvents := req.ExistingEvents
	if knownExistingEvents != nil {
		// Recovery and idle compaction already hold the full locked history.
		var index appendtx.Index[*session.Event]
		for _, e := range knownExistingEvents {
			index.Add(e, e)
		}
		req.ExistingEvents = index.Matches(req.Events)
		req.AllocateEventID = index.Allocator(s.eventIDGenerator)
		req.LastSeq = session.LastEventSeq(knownExistingEvents)
	} else {
		preparation, err := s.eventAppendPreparationContext(ctx, doc, req.Events, prewarm)
		if err != nil {
			return persistedDocument{}, session.PreparedAppendTransaction{}, err
		}
		req.ExistingEvents = preparation.existingEvents
		req.AllocateEventID = preparation.allocate
		req.LastSeq = preparation.lastSeq
	}
	id := strings.TrimSpace(req.TransactionID)
	req.Session, req.State, req.Now = doc.Session, doc.State, s.now()
	req.TransactionApplied = doc.AppliedTransactions[id]
	req.AppliedTransactionDigest = doc.AppliedTransactionDigests[id]
	tx, err := session.PrepareAppendTransaction(req)
	if err != nil {
		return persistedDocument{}, session.PreparedAppendTransaction{}, err
	}
	if err := s.stagePreparedEventAttachments(ctx, doc.Session.SessionID, &tx.Prepared); err != nil {
		return persistedDocument{}, session.PreparedAppendTransaction{}, err
	}
	doc.Session = tx.Session
	doc.State = cloneState(tx.State)
	if doc.PendingApprovals == nil {
		existingEvents := knownExistingEvents
		if existingEvents == nil {
			existingEvents, err = s.eventsForDocumentContext(ctx, doc)
			if err != nil {
				return persistedDocument{}, session.PreparedAppendTransaction{}, err
			}
		}
		doc.PendingApprovals = pendingApprovalsFromEvents(existingEvents)
	}
	session.ApplyPendingApprovalEvents(doc.PendingApprovals, tx.Prepared.Persisted)
	if tx.RecordTransaction {
		if doc.AppliedTransactions == nil {
			doc.AppliedTransactions = map[string]bool{}
		}
		doc.AppliedTransactions[tx.TransactionID] = true
		if doc.AppliedTransactionDigests == nil {
			doc.AppliedTransactionDigests = map[string]string{}
		}
		doc.AppliedTransactionDigests[tx.TransactionID] = tx.TransactionDigest
	}
	return doc, tx, nil
}

func (s *Store) writeDocumentWithEvents(
	ctx context.Context,
	doc persistedDocument,
	events []*session.Event,
	prewarm *eventAppendPrewarm,
) error {
	events = persistedEvents(events)
	if len(events) == 0 {
		return s.writeDocument(ctx, doc)
	}
	if err := s.writeRecoverableDocumentTransaction(ctx, doc, events, prewarm); err != nil {
		if documentWriteCommitted(err) {
			return &session.CommittedError{Err: err}
		}
		return err
	}
	return nil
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
	return appendtx.BatchResult(s.commitAppend(ctx, appendtx.Batch(req)))
}

func (s *Store) commitAppend(ctx context.Context, req appendtx.Request) (session.PreparedAppendTransaction, error) {
	prewarm, err := s.prewarmEventAppendIndexContext(ctx, req.Ref)
	if err != nil {
		return session.PreparedAppendTransaction{}, err
	}
	if err := s.mu.LockContext(ctx); err != nil {
		return session.PreparedAppendTransaction{}, err
	}
	defer s.mu.Unlock()

	var result session.PreparedAppendTransaction
	err = s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(req.Ref)
		if err != nil {
			return err
		}
		if err := authorizeDocumentMutation(&doc, req.Guard); err != nil {
			return err
		}
		next, tx, err := s.prepareAppendTransactionForDocument(ctx, doc, req.Changes, prewarm)
		if err != nil {
			return err
		}
		// A binding operation also commits the document's idle invalidation.
		if tx.Changed || req.Changes.MutateSession != nil {
			if err := s.writeDocumentWithEvents(ctx, next, tx.Prepared.Persisted, prewarm); err != nil {
				if session.IsCommitted(err) {
					result = tx
				}
				return err
			}
		}
		result = tx
		return nil
	})
	return result, err
}

func (s *Store) Events(
	ctx context.Context,
	req session.EventsRequest,
) ([]*session.Event, error) {
	_, events, err := s.readEventHistory(ctx, req.SessionRef, req.Limit, req.IncludeTransient)
	return events, err
}

// EventsPage streams one bounded forward sequence page from the event log.
func (s *Store) EventsPage(
	ctx context.Context,
	req session.EventPageRequest,
) (session.EventPage, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.EventPage{}, err
	}
	defer s.mu.Unlock()

	var out session.EventPage
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(req.SessionRef)
		if err != nil {
			return err
		}
		path, err := s.resolveWritePath(doc.Session)
		if err != nil {
			return err
		}
		out, err = s.readEventLogPage(ctx, path, req)
		return err
	}); err != nil {
		return session.EventPage{}, err
	}
	return out, nil
}

// EventCheckpoint returns one Session/event high-water cut while the Store
// and recovery locks exclude concurrent durable mutation.
func (s *Store) EventCheckpoint(
	ctx context.Context,
	ref session.SessionRef,
) (session.EventCheckpoint, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.EventCheckpoint{}, err
	}
	defer s.mu.Unlock()

	var out session.EventCheckpoint
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		path, err := s.resolveWritePath(doc.Session)
		if err != nil {
			return err
		}
		throughSeq, lastReplay, err := readEventLogCheckpoint(ctx, eventLogPath(path))
		if err != nil {
			return err
		}
		out = session.EventCheckpoint{
			Session:               session.CloneSession(doc.Session),
			ThroughSeq:            throughSeq,
			LastClientReplayEvent: lastReplay,
		}
		return nil
	}); err != nil {
		return session.EventCheckpoint{}, err
	}
	return out, nil
}

func (s *Store) BindController(
	ctx context.Context,
	req session.BindControllerRequest,
) (session.Session, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.Session{}, err
	}
	defer s.mu.Unlock()

	var out session.Session
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(req.SessionRef)
		if err != nil {
			return err
		}
		if err := authorizeDocumentMutation(&doc, req.MutationGuard); err != nil {
			return err
		}
		doc.Session.Controller = session.CloneControllerBinding(req.Binding)
		doc.Session.Revision++
		doc.Session.UpdatedAt = s.now()
		if err := s.writeDocument(ctx, doc); err != nil {
			return err
		}
		out = session.CloneSession(doc.Session)
		return nil
	}); err != nil {
		return session.Session{}, err
	}
	return out, nil
}

func (s *Store) BindControllerWithEvent(ctx context.Context, req session.BindControllerWithEventRequest) (session.Session, *session.Event, error) {
	tx, err := s.commitAppend(ctx, appendtx.BindController(req))
	if err != nil {
		return session.Session{}, nil, err
	}
	return session.CloneSession(tx.Session), tx.Prepared.Events[0], nil
}

func (s *Store) updateParticipant(
	ctx context.Context,
	ref session.SessionRef,
	guard session.MutationGuard,
	expectedRevision *uint64,
	mutate func(*session.Session) (bool, error),
) (session.Session, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.Session{}, err
	}
	defer s.mu.Unlock()

	var out session.Session
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		if err := authorizeDocumentMutation(&doc, guard); err != nil {
			return err
		}
		if err := session.CheckExpectedRevision(doc.Session, expectedRevision); err != nil {
			return err
		}
		changed, err := mutate(&doc.Session)
		if err != nil {
			return err
		}
		if changed {
			doc.Session.Revision++
			doc.Session.UpdatedAt = s.now()
			if err := s.writeDocument(ctx, doc); err != nil {
				if documentWriteCommitted(err) {
					out = session.CloneSession(doc.Session)
					return &session.CommittedError{Err: err}
				}
				return err
			}
		}
		out = session.CloneSession(doc.Session)
		return nil
	}); err != nil {
		if session.IsCommitted(err) {
			return out, err
		}
		return session.Session{}, err
	}
	return out, nil
}

func (s *Store) PutParticipant(ctx context.Context, req session.PutParticipantRequest) (session.Session, error) {
	return s.updateParticipant(ctx, req.SessionRef, req.MutationGuard, req.ExpectedRevision, func(active *session.Session) (bool, error) {
		return session.PutParticipantBindingWithDelegation(active, req.Binding, req.ExpectedDelegationID)
	})
}

func (s *Store) PutParticipantWithEvent(ctx context.Context, req session.PutParticipantWithEventRequest) (session.Session, *session.Event, error) {
	return appendtx.ParticipantResult(s.commitAppend(ctx, appendtx.PutParticipant(req)))
}

func (s *Store) RemoveParticipant(ctx context.Context, req session.RemoveParticipantRequest) (session.Session, error) {
	return s.updateParticipant(ctx, req.SessionRef, req.MutationGuard, req.ExpectedRevision, func(active *session.Session) (bool, error) {
		return session.RemoveParticipantBindingWithDelegation(active, req.ParticipantID, req.ExpectedDelegationID)
	})
}

func (s *Store) RemoveParticipantWithEvent(ctx context.Context, req session.RemoveParticipantWithEventRequest) (session.Session, *session.Event, error) {
	return appendtx.ParticipantResult(s.commitAppend(ctx, appendtx.RemoveParticipant(req)))
}

func (s *Store) SnapshotState(
	ctx context.Context,
	ref session.SessionRef,
) (map[string]any, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()

	var out map[string]any
	if err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		out = cloneState(doc.State)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) UpdateState(
	ctx context.Context,
	req session.UpdateStateRequest,
) (session.Session, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return session.Session{}, err
	}
	defer s.mu.Unlock()

	var out session.Session
	err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(req.SessionRef)
		if err != nil {
			return err
		}
		if err := authorizeDocumentMutation(&doc, req.MutationGuard); err != nil {
			return err
		}
		if err := session.CheckExpectedRevision(doc.Session, req.ExpectedRevision); err != nil {
			return err
		}
		if req.Update == nil {
			out = session.CloneSession(doc.Session)
			return nil
		}
		next, err := req.Update(cloneState(doc.State))
		if err != nil {
			return err
		}
		if err := session.ValidateState(next); err != nil {
			return err
		}
		doc.State = cloneState(next)
		doc.Session.Revision++
		doc.Session.UpdatedAt = s.now()
		out = session.CloneSession(doc.Session)
		if err := s.writeDocument(ctx, doc); err != nil {
			if documentWriteCommitted(err) {
				return &session.CommittedError{Err: err}
			}
			return err
		}
		return nil
	})
	return out, err
}

func (s *Store) LoadSession(
	ctx context.Context,
	req session.LoadSessionRequest,
) (session.LoadedSession, error) {
	doc, events, err := s.readEventHistory(ctx, req.SessionRef, req.Limit, req.IncludeTransient)
	if err != nil {
		return session.LoadedSession{}, err
	}
	return session.LoadedSession{
		Session: session.CloneSession(doc.Session),
		Events:  events,
		State:   cloneState(doc.State),
	}, nil
}
