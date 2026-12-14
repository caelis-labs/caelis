package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// WaitSession joins the same recovery as the startup scan. A blocked or
// failed scan of another Session cannot decide this one's readiness. A
// caller may stop waiting, but the Host owns recovery through fence release.
func (g *ApprovalRecoveryGate) WaitSession(ctx context.Context, ref session.SessionRef) error {
	if g == nil {
		return nil
	}
	ref = session.NormalizeSessionRef(ref)
	if g.scoped == nil || ref.SessionID == "" {
		return g.Wait(ctx)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.Start(context.Background())
	_, err := g.recoverTarget(ctx, ref)
	return err
}

type sessionRecovery struct {
	done   chan struct{}
	result approvalRecoverySweep
	err    error
}

// A foreground check may finish before the background list even starts.
// Keep its result until the scan completes so the scan can never take over
// a newly admitted execution. Waiters share a channel, including on cancel.
func (g *ApprovalRecoveryGate) recoverTarget(ctx context.Context, ref session.SessionRef) (approvalRecoverySweep, error) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return approvalRecoverySweep{}, context.Canceled
	}
	if g.lifetime == nil {
		err := g.err
		g.mu.Unlock()
		return approvalRecoverySweep{}, err
	}
	target, pending := g.flights[ref.SessionID]
	if result, done := g.settled[ref.SessionID]; done || (g.settled == nil && !pending) {
		g.mu.Unlock()
		return result, nil
	}
	if target == nil {
		target = &sessionRecovery{done: make(chan struct{})}
		g.flights[ref.SessionID] = target
		g.workers.Add(1)
		go g.runRecovery(ref, target)
	}
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return approvalRecoverySweep{}, ctx.Err()
	case <-target.done:
		return target.result, target.err
	}
}

func (g *ApprovalRecoveryGate) runRecovery(ref session.SessionRef, target *sessionRecovery) {
	defer g.workers.Done()
	ctx := g.lifetime
	target.err = g.retirePriorHostFence(ctx, ref)
	if target.err == nil && g.scoped != nil {
		var pending []session.PendingApproval
		pending, target.err = g.scoped.PendingApprovalsForSession(ctx, ref)
		if target.err == nil {
			target.result, target.err = settlePendingApprovals(ctx, g.store, pending)
		}
	}
	g.mu.Lock()
	if target.err != nil {
		g.flights[ref.SessionID] = nil
	} else {
		delete(g.flights, ref.SessionID)
		if g.settled != nil {
			g.settled[ref.SessionID] = target.result
		}
	}
	close(target.done)
	g.mu.Unlock()
}

func (g *ApprovalRecoveryGate) validateRecoveryAuthority() error {
	if g.authority.priorHostFences == nil {
		return nil
	}
	if strings.TrimSpace(g.authority.ownerID) == "" {
		return fmt.Errorf("appserver: prior Host fence recovery requires fence_owner_id")
	}
	if _, ok := g.store.(session.SessionFenceService); !ok {
		return fmt.Errorf("appserver: prior Host fence recovery requires a session fence service")
	}
	return nil
}

func (g *ApprovalRecoveryGate) sweepStartup(ctx context.Context) (approvalRecoverySweep, error) {
	var result approvalRecoverySweep
	if g.authority.priorHostFences == nil && g.scoped == nil {
		return sweepAbandonedApprovals(ctx, g.store)
	}
	// Snapshot identities before settlement can change their sort order.
	var refs []session.SessionRef
	for cursor := ""; ; {
		list, err := g.store.ListSessions(ctx, session.ListSessionsRequest{Cursor: cursor})
		if err != nil {
			return result, err
		}
		for _, item := range list.Sessions {
			refs = append(refs, item.SessionRef)
		}
		if strings.TrimSpace(list.NextCursor) == "" || cursor == list.NextCursor {
			break
		}
		cursor = list.NextCursor
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		completed, err := g.recoverTarget(ctx, ref)
		if errors.Is(err, session.ErrUnreadableSession) {
			continue
		}
		if err != nil {
			return result, err
		}
		result.deferUntil(completed.retryAt)
	}
	if g.scoped == nil {
		return sweepAbandonedApprovals(ctx, g.store)
	}
	return result, nil
}
