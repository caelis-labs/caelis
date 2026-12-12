package file

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/storetx"
)

var _ session.IdleCompactionStore = (*Store)(nil)
var _ session.CompactionReceiptStore = (*Store)(nil)

func authorizeDocumentMutation(doc *persistedDocument, guard session.MutationGuard) error {
	if err := session.AuthorizeMutationGuard(activeDocumentFence(*doc), guard); err != nil {
		return err
	}
	doc.Idle.Invalidate()
	return nil
}

func (s *Store) idleTransaction(ctx context.Context, ref session.SessionRef, update storetx.IdleUpdate) (*session.Event, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	var result *session.Event
	err := s.withRootLockContext(ctx, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		events, err := s.eventsForDocumentContext(ctx, doc)
		if err != nil {
			return err
		}
		loaded := session.LoadedSession{Session: doc.Session, State: doc.State, Events: events}
		mutation, err := update(&doc.Idle, activeDocumentFence(doc), loaded)
		if err != nil {
			return err
		}
		if mutation.ReleaseFence {
			doc.Fence = nil
		}
		if mutation.Event == nil {
			err := s.writeFenceDocument(ctx, doc)
			if documentWriteCommitted(err) {
				return &session.CommittedError{Err: err}
			}
			return err
		}
		next, tx, err := s.prepareAppendTransactionForDocument(ctx, doc, session.PrepareAppendTransactionRequest{
			Events: []*session.Event{mutation.Event}, ExistingEvents: events,
		}, nil)
		if err != nil {
			return err
		}
		if err := s.commitTransaction(ctx, persistedTransaction{Document: next, Events: tx.Prepared.Persisted}, nil, mutation.BeforeCommit); err != nil {
			if documentWriteCommitted(err) {
				result = tx.Prepared.Events[0]
				return &session.CommittedError{Err: err}
			}
			return err
		}
		result = tx.Prepared.Events[0]
		return nil
	})
	return result, err
}

// ReleaseSessionFenceForIdleCompaction is one atomic fence-to-window transition.
func (s *Store) ReleaseSessionFenceForIdleCompaction(ctx context.Context, req session.ReleaseForIdleCompactionRequest) (session.IdleCompactionWindow, error) {
	var window session.IdleCompactionWindow
	_, err := s.idleTransaction(ctx, req.Release.SessionRef, func(state *session.IdleCompactionState, active session.SessionFence, loaded session.LoadedSession) (storetx.IdleMutation, error) {
		var err error
		window, err = state.Release(req, active, loaded, s.now())
		return storetx.IdleMutation{ReleaseFence: err == nil}, err
	})
	return window, err
}

// IssueIdleCompactionGrant fixes one checkpoint and its nonrenewable 2s deadline.
func (s *Store) IssueIdleCompactionGrant(ctx context.Context, req session.IssueIdleCompactionGrantRequest) (session.IdleCompactionGrant, error) {
	var grant session.IdleCompactionGrant
	_, err := s.idleTransaction(ctx, req.Window.SessionRef(), func(state *session.IdleCompactionState, active session.SessionFence, loaded session.LoadedSession) (storetx.IdleMutation, error) {
		var err error
		grant, err = state.IssueGrant(req, active, loaded, s.now())
		return storetx.IdleMutation{}, err
	})
	return grant, err
}

// AppendIdleCompactionCheckpoint consumes the grant in the checkpoint transaction.
func (s *Store) AppendIdleCompactionCheckpoint(ctx context.Context, req session.AppendIdleCompactionCheckpointRequest) (*session.Event, error) {
	return s.idleTransaction(ctx, req.Grant.SessionRef(), storetx.IdleCheckpoint(req, s.now))
}

// RevokeIdleCompaction cannot revoke a later job's window.
func (s *Store) RevokeIdleCompaction(ctx context.Context, window session.IdleCompactionWindow) error {
	_, err := s.idleTransaction(ctx, window.SessionRef(), func(state *session.IdleCompactionState, _ session.SessionFence, _ session.LoadedSession) (storetx.IdleMutation, error) {
		state.RevokeWindow(window)
		return storetx.IdleMutation{}, nil
	})
	return err
}

// BeginCompactionAttempt reserves a bounded accounting record before dispatch.
func (s *Store) BeginCompactionAttempt(ctx context.Context, req session.BeginCompactionAttemptRequest) (session.CompactionReceiptTicket, error) {
	var ticket session.CompactionReceiptTicket
	_, err := s.idleTransaction(ctx, req.Window.SessionRef(), func(state *session.IdleCompactionState, active session.SessionFence, loaded session.LoadedSession) (storetx.IdleMutation, error) {
		var err error
		ticket, err = state.BeginAttempt(req, active, loaded, s.now())
		return storetx.IdleMutation{}, err
	})
	return ticket, err
}

// StageCompactionReceipt seals terminal accounting independently of the foreground fence.
func (s *Store) StageCompactionReceipt(ctx context.Context, ticket session.CompactionReceiptTicket, result session.CompactionAttemptResult) error {
	_, err := s.idleTransaction(ctx, ticket.SessionRef(), func(state *session.IdleCompactionState, _ session.SessionFence, _ session.LoadedSession) (storetx.IdleMutation, error) {
		return storetx.IdleMutation{}, state.StageReceipt(ticket, result)
	})
	return err
}

// FinalizeCompactionReceipt atomically appends the sealed journal and clears pending state.
func (s *Store) FinalizeCompactionReceipt(ctx context.Context, ticket session.CompactionReceiptTicket) error {
	_, err := s.idleTransaction(ctx, ticket.SessionRef(), func(state *session.IdleCompactionState, _ session.SessionFence, loaded session.LoadedSession) (storetx.IdleMutation, error) {
		event, err := state.FinalizeReceipt(ticket, loaded)
		return storetx.IdleMutation{Event: event}, err
	})
	return err
}

// CancelCompactionReservation reconciles a rejected start hook without billing
// a provider request that the SDK proved it did not dispatch.
func (s *Store) CancelCompactionReservation(ctx context.Context, req session.BeginCompactionAttemptRequest) error {
	_, err := s.idleTransaction(ctx, req.Window.SessionRef(), func(state *session.IdleCompactionState, _ session.SessionFence, _ session.LoadedSession) (storetx.IdleMutation, error) {
		return storetx.IdleMutation{}, state.CancelReservation(req)
	})
	return err
}

// RecoverCompactionReceipts uses the same exclusive product-Host proof as prior
// fence recovery. The ordinary Store does not expose this privileged operation.
func (s priorHostFenceService) RecoverCompactionReceipts(ctx context.Context, ref session.SessionRef, currentHost string) error {
	if s.store == nil || s.authorize == nil || currentHost == "" {
		return fileFenceConflict(ref, "receipt recovery is not authorized")
	}
	release, ok := s.authorize(ctx)
	if !ok || release == nil {
		return fileFenceConflict(ref, "product Host ownership is not held")
	}
	defer release()
	store := s.store
	if err := store.mu.LockContext(ctx); err != nil {
		return err
	}
	defer store.mu.Unlock()
	return store.withRootLockContext(ctx, func() error {
		doc, err := store.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		epoch := doc.Idle.Epoch
		events := doc.Idle.RecoverReceipts(currentHost, ref, store.now())
		if len(events) == 0 {
			if doc.Idle.Epoch != epoch {
				return store.writeFenceDocument(ctx, doc)
			}
			return nil
		}
		next, tx, err := store.prepareAppendTransactionForDocument(ctx, doc, session.PrepareAppendTransactionRequest{Events: events}, nil)
		if err != nil {
			return err
		}
		err = store.commitTransaction(ctx, persistedTransaction{Document: next, Events: tx.Prepared.Persisted}, nil, nil)
		if documentWriteCommitted(err) {
			return &session.CommittedError{Err: err}
		}
		return err
	})
}
