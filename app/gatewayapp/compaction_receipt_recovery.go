package gatewayapp

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// recoverCompactionReceipts is a startup-only use of the existing exclusive
// Host capability to settle any pre-unification pending compaction receipts
// stored in v2 rollout documents. No activation, Turn, or provider call is created.
func recoverCompactionReceipts(ctx context.Context, sessions session.Lifecycle, capability session.PriorHostFenceService, owner string) error {
	recovery, ok := capability.(session.PriorHostCompactionReceiptRecovery)
	if !ok {
		return nil
	}
	cursor := ""
	for {
		listed, err := sessions.ListSessions(ctx, session.ListSessionsRequest{Cursor: cursor, Limit: 200})
		if err != nil {
			return err
		}
		for _, entry := range listed.Sessions {
			err := recovery.RecoverCompactionReceipts(ctx, session.SessionRef{SessionID: entry.SessionID}, owner)
			if err != nil && !session.IsCommitted(err) && !errors.Is(err, session.ErrUnreadableSession) {
				return err
			}
		}
		if listed.NextCursor == "" {
			return nil
		}
		if listed.NextCursor == cursor {
			return errors.New("compaction receipt recovery listing did not advance")
		}
		cursor = listed.NextCursor
	}
}
