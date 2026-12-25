package inmemory

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func (r *record) authorizeMutation(guard session.MutationGuard) error {
	if err := session.AuthorizeMutationGuard(r.fence, guard); err != nil {
		return err
	}
	r.idle.Invalidate()
	return nil
}

// RecoverCompactionReceipts uses the same exclusive product-Host proof as prior
// fence recovery. Ordinary Store operations cannot declare an old Host dead.
func (s priorHostFenceService) RecoverCompactionReceipts(ctx context.Context, ref session.SessionRef, currentHost string) error {
	if s.store == nil || s.authorize == nil || currentHost == "" {
		return fenceConflict(ref, "receipt recovery is not authorized")
	}
	release, ok := s.authorize(ctx)
	if !ok || release == nil {
		return fenceConflict(ref, "product Host ownership is not held")
	}
	defer release()
	store := s.store
	store.mu.Lock()
	defer store.mu.Unlock()
	record, ok := store.lookupLocked(ref)
	if !ok {
		return session.ErrSessionNotFound
	}
	state := session.CloneIdleCompactionState(record.idle)
	events := state.RecoverReceipts(currentHost, ref, store.now())
	if len(events) == 0 {
		record.idle = state
		return nil
	}
	tx, err := store.prepareAppendTransactionForRecord(record, session.PrepareAppendTransactionRequest{Events: events})
	if err != nil {
		return err
	}
	store.applyAppendTransactionToRecord(record, tx)
	record.idle = state
	return nil
}
