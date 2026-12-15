package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type runner struct {
	toolSequence  atomic.Uint64
	runID         string
	ctx           context.Context
	cancelFn      context.CancelFunc
	observer      agent.SourceEventObserver
	observerMu    sync.Mutex
	ownership     liveContentOwnership
	done          chan struct{}
	mu            sync.Mutex
	cancelled     bool
	closed        bool
	finished      bool
	completionErr error
	submissions   []agent.Submission
	interrupt     context.CancelFunc // Current foreground request only, under mu.
	inputReady    chan struct{}
	cancelHook    func() error
	dispatcher    *runnerSubmissionDispatcher

	controllerCalls *controllerCallScope
}

func newRunner(ctx context.Context, runID string, cancel context.CancelFunc, observer agent.SourceEventObserver) *runner {
	if ctx == nil {
		ctx = context.Background()
	}
	return &runner{
		runID:      runID,
		ctx:        ctx,
		cancelFn:   cancel,
		observer:   observer,
		done:       make(chan struct{}),
		inputReady: make(chan struct{}),
	}
}

func (r *runner) RunID() string { return r.runID }

func (r *runner) Submit(sub agent.Submission) error {
	return r.SubmitContext(context.Background(), sub)
}

func (r *runner) SubmitBatch(ctx context.Context, inputs []agent.AgentCommunicationInput) error {
	if len(inputs) == 0 {
		return errors.New("agent-sdk/runtime: input batch is empty")
	}
	return r.SubmitContext(ctx, agent.Submission{Kind: agent.SubmissionKindAgentCommunication, Inputs: inputs})
}

func (r *runner) SubmitContext(ctx context.Context, sub agent.Submission) error {
	if err := agent.ValidateSubmissionInputs(sub); err != nil {
		return err
	}
	if sub.Kind != agent.SubmissionKindConversation && sub.Kind != agent.SubmissionKindAgentCommunication {
		return fmt.Errorf("agent-sdk/runtime: unsupported submission kind %q", sub.Kind)
	}
	if sub.Kind == agent.SubmissionKindAgentCommunication && len(sub.Inputs) == 0 {
		if err := session.ValidateAgentCommunicationActor(sub.Actor); err != nil {
			return fmt.Errorf("agent-sdk/runtime: %w", err)
		}
	}
	return r.submitContext(ctx, sub)
}

// submitRuntimeModelContext is intentionally available only to Runtime
// orchestration. The public Runner API rejects this kind so SDK consumers
// cannot create hidden canonical model input.
func (r *runner) submitRuntimeModelContext(ctx context.Context, sub agent.Submission) error {
	if sub.Kind != runtimeinput.ModelContext || !session.ActorRefHasIdentity(sub.Actor) {
		return errors.New("agent-sdk/runtime: invalid runtime model-context submission")
	}
	return r.submitContext(ctx, sub)
}

func (r *runner) submitContext(ctx context.Context, sub agent.Submission) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return submissionNotDispatchedError(err)
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return agent.ErrRunInputClosed
	}
	dispatcher := r.dispatcher
	if dispatcher != nil {
		r.mu.Unlock()
		err := dispatcher.submit(ctx, sub)
		if sub.Kind == agent.SubmissionKindConversation && (err == nil || errorcode.Is(err, errorcode.UnknownOutcome)) {
			taskScopeFromContext(r.ctx).revoke(errTaskAuthorizationChanged, false)
		}
		return err
	}
	if sub.Kind == agent.SubmissionKindConversation {
		keep, _ := ctx.Value(reviewRecheckKey{}).(rechecks)
		taskScopeFromContext(r.ctx).revokeExcept(errTaskAuthorizationChanged, false, keep)
	}
	r.submissions = append(r.submissions, agent.CloneSubmission(sub))
	if len(r.submissions) == 1 {
		close(r.inputReady)
	}
	var interrupt context.CancelFunc
	if isUserSteer(sub) {
		interrupt = r.interrupt
	}
	r.mu.Unlock()
	if interrupt != nil {
		interrupt()
	}
	return nil
}

func isUserSteer(sub agent.Submission) bool {
	return sub.Kind == agent.SubmissionKindConversation &&
		(sub.Actor.Kind == "" || sub.Actor.Kind == session.ActorKindUser) &&
		(strings.TrimSpace(sub.Text) != "" || len(sub.ContentParts) > 0)
}

// The queue remains authoritative even when mail closed inputReady first or
// a steer arrived during assembly, before a provider could be interrupted.
func (r *runner) checkGenerationLocked() error {
	if r.cancelled {
		return context.Canceled
	}
	if slices.ContainsFunc(r.submissions, isUserSteer) {
		return runtimeinput.ErrSteered
	}
	return r.ctx.Err()
}

func (c *localInputContext) BeginGeneration(interrupt context.CancelFunc) error {
	r := c.runner
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkGenerationLocked(); err != nil {
		return err
	}
	r.interrupt = interrupt
	return nil
}

func (c *localInputContext) EndGeneration() {
	c.runner.mu.Lock()
	c.runner.interrupt = nil
	c.runner.mu.Unlock()
}

// A successful check releases the entire batch. Later input still revokes
// pending authorizations but cannot discard committed calls or their results.
func (c *localInputContext) ReleaseToolBatch() error {
	c.runner.mu.Lock()
	defer c.runner.mu.Unlock()
	return c.runner.checkGenerationLocked()
}

func (r *runner) setSubmissionHandler(ctx context.Context, handler func(context.Context, agent.Submission) error) error {
	if r == nil || handler == nil {
		return errors.New("agent-sdk/runtime: submission handler is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return agent.ErrRunInputClosed
	}
	if r.dispatcher != nil {
		return errors.New("agent-sdk/runtime: submission handler is already installed")
	}
	if len(r.submissions) != 0 {
		return errors.New("agent-sdk/runtime: submission handler cannot replace queued submissions")
	}
	r.dispatcher = newRunnerSubmissionDispatcher(ctx, handler)
	return nil
}

func (r *runner) drainSubmissions() []agent.Submission {
	return r.drainInput(false)
}

func (r *runner) inputReadySignal() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inputReady
}

// drainFinalSubmissions atomically closes input only when the final safe point
// has no continuation. A later sender can then reselect a new Turn safely.
func (r *runner) drainFinalSubmissions() []agent.Submission {
	return r.drainInput(true)
}

func (r *runner) drainInput(final bool) []agent.Submission {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.submissions
	r.submissions = nil
	if len(out) > 0 {
		r.inputReady = make(chan struct{})
	}
	if final && len(out) == 0 {
		r.closed = true
	}
	return out
}

func (r *runner) Cancel() agent.CancelResult {
	r.mu.Lock()
	if r.cancelled || r.finished {
		r.mu.Unlock()
		return agent.CancelResult{Status: agent.CancelStatusAlreadyCancelled}
	}
	r.cancelled = true
	r.closed = true
	cancelFn := r.cancelFn
	cancelHook := r.cancelHook
	r.mu.Unlock()

	taskScopeFromContext(r.ctx).revoke(context.Canceled, true)
	if cancelFn != nil {
		cancelFn()
	}
	result := agent.CancelResult{Status: agent.CancelStatusCancelled}
	if cancelHook != nil {
		if err := cancelHook(); err != nil {
			result.Err = err
		}
	}
	return result
}

func (r *runner) setCancelHook(fn func() error) {
	r.mu.Lock()
	cancelled := r.cancelled
	r.cancelHook = fn
	r.mu.Unlock()
	if cancelled && fn != nil {
		_ = fn()
	}
}

func (r *runner) Close() error {
	if r == nil {
		return nil
	}
	return r.Cancel().Err
}

func (r *runner) WaitCompletion(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-r.done:
		r.mu.Lock()
		err := r.completionErr
		r.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *runner) PublishEvent(event *session.Event) {
	r.publishEvent(event)
}

func (r *runner) PublishSourceEvent(event agent.SourceEvent) {
	r.publishSourceEvent(event)
}

func (r *runner) publishEvent(event *session.Event) {
	if r == nil || event == nil {
		return
	}
	r.publishSourceEvent(agent.SourceEvent{Canonical: event})
}

func (r *runner) publishSourceEvent(event agent.SourceEvent) {
	if r == nil || (event.Canonical == nil && event.Native == nil && event.Err == nil) {
		return
	}
	r.publish(event)
}

func (r *runner) publishError(err error) {
	if r == nil || err == nil {
		return
	}
	r.mu.Lock()
	if r.completionErr == nil {
		r.completionErr = err
	}
	r.mu.Unlock()
	r.publish(agent.SourceEvent{Err: err})
}

func (r *runner) publish(event agent.SourceEvent) {
	if r == nil || r.observer == nil {
		return
	}
	r.observerMu.Lock()
	event = agent.CloneSourceEvent(event)
	event.CanonicalContentAlreadyPublished |= r.ownership.observe(event.Canonical)
	_ = r.observer.ObserveSourceEvent(r.ctx, event)
	r.observerMu.Unlock()
}

// finish waits for accepted steering to settle under the same writer as the
// Turn before releasing ownership and signalling completion.
func (r *runner) finish(endTurn func() error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return
	}
	r.finished = true
	r.closed = true
	dispatcher := r.dispatcher
	r.mu.Unlock()
	if dispatcher != nil {
		dispatcher.close(agent.ErrRunInputClosed)
		<-dispatcher.done
	}
	if endTurn != nil {
		if err := endTurn(); err != nil {
			r.publishError(err)
		}
	}
	close(r.done)
}
