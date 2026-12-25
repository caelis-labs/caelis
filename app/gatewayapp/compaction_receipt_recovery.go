package gatewayapp

import (
	"context"
	"errors"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// recoverCompactionReceipts is a startup-only use of the existing exclusive
// Host capability to settle any pre-unification pending compaction receipts
// stored in v2 rollout documents. No activation, Turn, or provider call is created.
// A failure on one Session does not stop recovery of remaining Sessions or later
// pages; non-ignored errors are aggregated unless ctx is cancelled or expires.
func recoverCompactionReceipts(ctx context.Context, sessions session.Lifecycle, capability session.PriorHostFenceService, owner string) error {
	recovery, ok := capability.(session.PriorHostCompactionReceiptRecovery)
	if !ok {
		return nil
	}
	var errs []error
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			return errors.Join(errs...)
		}
		listed, err := sessions.ListSessions(ctx, session.ListSessionsRequest{Cursor: cursor, Limit: 200})
		if err != nil {
			errs = append(errs, err)
			return errors.Join(errs...)
		}
		for _, entry := range listed.Sessions {
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				return errors.Join(errs...)
			}
			err := recovery.RecoverCompactionReceipts(ctx, session.SessionRef{SessionID: entry.SessionID}, owner)
			if err == nil || session.IsCommitted(err) || errors.Is(err, session.ErrUnreadableSession) {
				continue
			}
			errs = append(errs, fmt.Errorf("session %q: %w", entry.SessionID, err))
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return errors.Join(errs...)
			}
		}
		if listed.NextCursor == "" {
			return errors.Join(errs...)
		}
		if listed.NextCursor == cursor {
			errs = append(errs, errors.New("compaction receipt recovery listing did not advance"))
			return errors.Join(errs...)
		}
		cursor = listed.NextCursor
	}
}
