package chat

import (
	"context"
	"errors"
	"sync"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

var errResumeInputPending = errors.New("chat: new input before resumed request dispatch")

// Draining a nonempty batch starts a fresh queue generation. Submit closes its signal on the
// first accepted item, even while the previous batch is still being committed.
// The first dispatch samples that generation once; provider retries share the
// admitted request. A rejected assembly gets a new generation after the drain.
func resumedInputGate(ctx agent.Context) func() error {
	ready := agent.InputReady(ctx)
	if ready == nil {
		return nil
	}
	return sync.OnceValue(func() error {
		select {
		case <-ready:
			return errResumeInputPending
		default:
			return nil
		}
	})
}

func (a *Agent) drainPendingSubmissions(
	ctx agent.Context,
	messages *[]model.Message,
	yield func(*session.Event) bool,
) (bool, error) {
	if ctx == nil {
		return false, nil
	}
	return a.drainSubmissions(ctx, ctx.DrainSubmissions(), messages, nil, yield)
}

func (a *Agent) drainFinalSubmissions(ctx agent.Context, messages *[]model.Message, reply *session.Event, yield func(*session.Event) bool) (bool, error) {
	drainer, ok := ctx.(runtimeinput.FinalSubmissionDrainer)
	if !ok {
		return a.drainSubmissions(ctx, ctx.DrainSubmissions(), messages, reply, yield)
	}
	for {
		drained, err := drainer.DrainFinalSubmissions()
		if err != nil {
			return false, err
		}
		accepted, err := a.drainSubmissions(ctx, drained, messages, reply, yield)
		if accepted || err != nil || len(drained) == 0 {
			return accepted, err
		}
		// Ignored or empty submissions do not continue the model loop. Drain
		// again so a concurrent valid input is admitted or closure is atomic.
	}
}

func (a *Agent) drainSubmissions(ctx agent.Context, drained []agent.Submission, messages *[]model.Message, reply *session.Event, yield func(*session.Event) bool) (bool, error) {
	accepted := false
	committer, hasCommitter := ctx.(runtimeinput.SubmissionCommitter)
	for _, submission := range drained {
		if hasCommitter && (len(submission.Inputs) > 0 || isModelInputSubmission(submission)) {
			committed, err := committer.CommitSubmission(submission, reply)
			if err != nil {
				return accepted, err
			}
			*messages = append(*messages, committed...)
			if len(committed) > 0 {
				accepted = true
				reply = nil
			}
			continue
		}
		if len(submission.Inputs) > 0 {
			return accepted, errors.New("Agent communication batch requires Runtime safe-point persistence")
		}
		if !isModelInputSubmission(submission) {
			continue
		}
		event, err := runtimeinput.NewEvent(submission.Kind, agent.AgentCommunicationInput{
			Source: submission.Actor, Input: submission.Text, DisplayInput: submission.DisplayInput, ContentParts: submission.ContentParts,
		}, submission.Metadata)
		if err != nil {
			return accepted, err
		}
		if event == nil {
			continue
		}
		if reply != nil {
			if !yield(reply) {
				return accepted, context.Canceled
			}
			*messages = append(*messages, *reply.Message)
			reply = nil
		}
		if !yield(event) {
			return accepted, context.Canceled
		}
		*messages = append(*messages, *event.Message)
		accepted = true
	}
	return accepted, nil
}

func isModelInputSubmission(sub agent.Submission) bool {
	switch sub.Kind {
	case agent.SubmissionKindConversation, agent.SubmissionKindAgentCommunication, runtimeinput.ModelContext:
		return true
	default:
		return false
	}
}
