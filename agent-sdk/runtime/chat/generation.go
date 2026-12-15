package chat

import (
	"context"
	"errors"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// generateForeground registers only at actual dispatch. Request preparation,
// compaction, receipt persistence and tool execution keep their Turn owner.
// Transport retries and backoff share the same interruptible child context.
func generateForeground(ctx context.Context, gate runtimeinput.GenerationGate, resume func() error, llm model.LLM, request *model.Request, watchdog *generationWatchdog, yield func(*session.Event) bool) (collectedResponse, error) {
	if gate == nil {
		if resume != nil {
			ctx = context.WithValue(ctx, sdkctx.DispatchGateKey{}, resume)
		}
		return collectFinalResponse(ctx, llm, request, watchdog, yield)
	}
	child, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer gate.EndGeneration()
	dispatch := func() error {
		if resume != nil {
			if err := resume(); err != nil {
				return err
			}
		}
		return gate.BeginGeneration(func() { cancel(sdkctx.ErrGenerationSteered) })
	}
	child = context.WithValue(child, sdkctx.DispatchGateKey{}, dispatch)
	// Keep the synchronous iterator on this goroutine. Even a provider slow to
	// observe cancellation must exit before we can commit input or issue anew.
	collected, err := collectFinalResponse(child, llm, request, watchdog, func(event *session.Event) bool {
		return child.Err() == nil && (yield == nil || yield(event))
	})
	if ctx.Err() != nil {
		return collected, ctx.Err()
	}
	if errors.Is(context.Cause(child), sdkctx.ErrGenerationSteered) && (err == nil || errorcode.Is(err, errorcode.Cancelled)) {
		err = runtimeinput.ErrSteered
	}
	return collected, err
}

// publishedAttempt retains only the transformed body delivered to observers.
// Reasoning, signing material and proposed tool arguments never enter it.
type publishedAttempt struct {
	id   string
	body strings.Builder
}

func (p *publishedAttempt) observe(e *session.Event) {
	if !session.IsUIOnly(e) {
		return
	}
	if e.Lifecycle != nil && e.Lifecycle.Status == session.LifecycleStatusModelAttemptReset {
		p.id = ""
		p.body.Reset()
		return
	}
	if e.Type == session.EventTypeAssistant {
		p.id = e.MessageID
		if session.ProtocolSessionUpdateType(e) == string(session.ProtocolUpdateTypeAgentMessage) {
			p.body.WriteString(e.Text)
		}
	}
}

// Retire the speculative narrative by ID (including any thought chunks).
// Commit only a client replay mirror with the first input, never a partial
// assistant message in provider history.
func (a *Agent) applySteer(ctx agent.Context, history *chatHistory, p *publishedAttempt, request *model.Request, receipts []model.Invocation, yield func(*session.Event) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var reply *session.Event
	if p.id != "" {
		reset := session.NewModelAttemptResetForMessage(model.AttemptReset{}, p.id)
		reset.Lifecycle.Reason = "user_steering"
		if !yield(reset) {
			return context.Canceled
		}
		if strings.TrimSpace(p.body.String()) != "" {
			reply = &session.Event{
				Type: session.EventTypeAssistant, Visibility: session.VisibilityMirror,
				MessageID: p.id, IntermediateReply: true,
				Text: p.body.String() + "\n\n[Interrupted by user input]",
			}
		}
	}
	// A dispatched provider-side tool may have taken effect before even the
	// first delta. Retire the narrative, but never retry or mark input applied.
	if len(receipts) > 0 && model.UsesProviderExecutedTools(a.model, request) {
		return errorcode.New(errorcode.UnknownOutcome, "provider tool execution may have taken effect before steering; confirm its outcome before retrying")
	}
	if _, err := a.drainSubmissions(ctx, ctx.DrainSubmissions(), &history.live, reply, yield); err != nil {
		return err
	}
	return runtimeinput.ErrSteered
}
