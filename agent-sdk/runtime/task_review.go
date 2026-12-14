package runtime

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

type continuationKey struct{}
type pendingReviewKey struct{}
type reviewRecheckKey struct{}
type rechecks map[*taskContinuation]map[tool.InvocationContext]context.Context

type pendingReview struct {
	work      *taskContinuation
	execution tool.InvocationContext
}

// WithPendingApprovalRecheck marks live RequestApproval contexts for
// re-evaluation by the caller of SubmitContext. The scheduler must exclude
// settlement until submission returns and recheck accepted input before
// deciding. This neither supplies a decision nor exempts new invocations.
func WithPendingApprovalRecheck(ctx context.Context, reviews ...context.Context) context.Context {
	calls := rechecks{}
	for _, review := range reviews {
		if review == nil {
			continue
		}
		pending, ok := review.Value(pendingReviewKey{}).(pendingReview)
		if !ok || pending.work == nil || review.Err() != nil {
			continue
		}
		if calls[pending.work] == nil {
			calls[pending.work] = make(map[tool.InvocationContext]context.Context)
		}
		calls[pending.work][pending.execution] = review
	}
	if len(calls) == 0 {
		return ctx
	}
	return context.WithValue(ctx, reviewRecheckKey{}, calls)
}

// A script may be waiting on several approvals. Preserving those calls
// must not let the script continue into unrelated effects after steering.
func (w *taskContinuation) keepPending(calls map[tool.InvocationContext]context.Context) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	allowed := make(map[tool.InvocationContext]bool)
	for call, ctx := range calls {
		if ctx.Err() == nil && call.ItemID != "" && (w.allowedAfterSteering == nil || w.allowedAfterSteering[call]) {
			allowed[call] = true
		}
	}
	w.allowedAfterSteering = allowed
	return len(allowed) > 0
}

func continuationDispatchAllowed(ctx context.Context) bool {
	w, _ := ctx.Value(continuationKey{}).(*taskContinuation)
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.allowedAfterSteering == nil || w.allowedAfterSteering[tool.InvocationFromContext(ctx)]
}
