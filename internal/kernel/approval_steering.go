package kernel

import (
	"context"
	"slices"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// lockAfterSubmission serializes automatic settlement with admission, without
// holding the queue mutex across a potentially external Runner call.
func (c *approvalCoordinator) lockAfterSubmission(ctx context.Context) error {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		done := c.submitting
		if done == nil {
			return nil
		}
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (h *turnHandle) submitInput(ctx context.Context, runner agent.Runner, req SubmitRequest, userText string) error {
	if req.Kind != SubmissionKindConversation {
		return submitRunnerInput(ctx, runner, req)
	}
	c := h.approvals
	if err := c.lockAfterSubmission(ctx); err != nil {
		return err
	}
	c.submitting = make(chan struct{})
	var reviews []context.Context
	for _, p := range c.queue {
		if p.reviewCtx != nil {
			reviews = append(reviews, p.reviewCtx)
		}
	}
	c.mu.Unlock()

	err := submitRunnerInput(runtime.WithPendingApprovalRecheck(ctx, reviews...), runner, req)
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() { close(c.submitting); c.submitting = nil }()
	if err != nil && !errorcode.Is(err, errorcode.UnknownOutcome) {
		return err
	}
	// The native runner may still be waiting for this approval before it
	// reaches the input safe point. Only original user text can affect scope.
	for _, p := range c.queue {
		if p.publishOnActivate {
			continue
		}
		if err != nil || req.Actor.Kind != "" && req.Actor.Kind != session.ActorKindUser {
			p.uncertain = true
			continue
		}
		p.steering = append(p.steering, userText)
	}
	return err
}

// decidePending keeps one admission, request, model selection and deadline.
// A stale allow or denial never reaches the queue or the terminal review event.
func (c *approvalCoordinator) decidePending(ctx context.Context, p *pendingApproval, approver approval.Approver, req ApprovalReviewRequest) (ApprovalReviewResult, error) {
	if err := c.lockAfterSubmission(ctx); err != nil {
		return ApprovalReviewResult{}, err
	}
	for {
		if c.pending[p.id] != p || p.uncertain {
			c.mu.Unlock()
			return ApprovalReviewResult{}, context.Canceled
		}
		req.Steering = slices.Clone(p.steering)
		c.mu.Unlock()
		result, err := approver.Decide(ctx, req)
		if err != nil {
			return ApprovalReviewResult{}, err
		}
		if err := c.lockAfterSubmission(ctx); err != nil {
			return ApprovalReviewResult{}, err
		}
		if len(req.Steering) != len(p.steering) || p.uncertain {
			continue
		}
		response := approval.RuntimeResponseFromFinalReview(result)
		err = c.resolveLocked(p, ApprovalDecision{Outcome: response.Outcome, OptionID: response.OptionID, Approved: response.Approved, Reason: response.Reason, ReviewText: result.DisplayText})
		c.mu.Unlock()
		return result, err
	}
}
