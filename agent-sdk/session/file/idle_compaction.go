package file

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func authorizeDocumentMutation(doc *persistedDocument, guard session.MutationGuard) error {
	if err := session.AuthorizeMutationGuard(activeDocumentFence(*doc), guard); err != nil {
		return err
	}
	doc.Idle.Invalidate()
	return nil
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
	return store.withSessionLock(ctx, ref, func() error {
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
