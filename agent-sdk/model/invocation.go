package model

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/google/uuid"
)

// Invocation is one actual provider attempt. It contains no prompt or response
// text. A receipt at attempt termination does not prove crash-time completeness.
type Invocation struct {
	ID string
	// StartedAt is captured once immediately before this actual provider attempt.
	StartedAt  time.Time
	FinishedAt time.Time
	Provider   string
	Model      string
	Usage      Usage
	Outcome    string
}

type invocationObserverKey struct{}

type invocationUsageKey struct{}
type invocationUsage struct {
	mu     sync.Mutex
	latest Usage
}

// RecordInvocationUsage retains a provider-normalized cumulative measurement
// as soon as it is decoded, even if no successful response is emitted later.
// It updates only the current actual attempt, never adds cumulative chunks,
// and is a no-op outside Generate's invocation accounting context.
func RecordInvocationUsage(ctx context.Context, usage Usage) {
	if !usage.IsReported() {
		return
	}
	if state, _ := ctx.Value(invocationUsageKey{}).(*invocationUsage); state != nil {
		state.mu.Lock()
		state.latest = usage
		state.mu.Unlock()
	}
}

// WithInvocationObserver installs a synchronous, caller-owned accounting sink.
// Provider payloads cannot install observers or choose invocation identities.
func WithInvocationObserver(ctx context.Context, observer func(Invocation)) context.Context {
	if observer == nil {
		return ctx
	}
	if parent, _ := ctx.Value(invocationObserverKey{}).(func(Invocation)); parent != nil {
		next := observer
		observer = func(in Invocation) { next(in); parent(in) }
	}
	return context.WithValue(ctx, invocationObserverKey{}, observer)
}

type invocationAdmissionKey struct{}

// WithInvocationAdmission installs an embedding-owned gate before each actual
// provider attempt, including retries. Rejection creates no invocation receipt.
// A gate error stops request recovery; it is not a provider transport failure.
func WithInvocationAdmission(ctx context.Context, admit func(context.Context, *Request) error) context.Context {
	if admit == nil {
		return ctx
	}
	if parent, ok := ctx.Value(invocationAdmissionKey{}).(func(context.Context, *Request) error); ok {
		next := admit
		admit = func(ctx context.Context, req *Request) error {
			if err := parent(ctx, req); err != nil {
				return err
			}
			return next(ctx, req)
		}
	}
	return context.WithValue(ctx, invocationAdmissionKey{}, admit)
}

type invocationStartKey struct{}

// WithInvocationStart installs a fallible pre-dispatch hook after admission and
// request preparation. The fixed identity is reserved before provider execution.
// Rejection sends no provider request and emits no terminal invocation receipt.
// Errors stay with the hook's owner, which retains any uncertain reservation;
// transport recovery must not repeat the hook under a fresh invocation identity.
func WithInvocationStart(ctx context.Context, start func(context.Context, Invocation, *Request) error) context.Context {
	if start == nil {
		return ctx
	}
	if parent, ok := ctx.Value(invocationStartKey{}).(func(context.Context, Invocation, *Request) error); ok {
		next := start
		start = func(ctx context.Context, in Invocation, req *Request) error {
			if err := parent(ctx, in, req); err != nil {
				return err
			}
			return next(ctx, in, req)
		}
	}
	return context.WithValue(ctx, invocationStartKey{}, start)
}

// InvocationTracker is implemented by request gates and retry wrappers that
// delegate accounting to their actual provider attempts rather than counting
// their own admission or orchestration as an attempt.
type InvocationTracker interface{ TracksInvocations() }

// invocationGateError preserves the owner's cause while preventing transport
// retries from replaying admission or an uncertain pre-dispatch reservation.
type invocationGateError struct{ cause error }

func (e *invocationGateError) Error() string { return e.cause.Error() }
func (e *invocationGateError) Unwrap() error { return e.cause }
func (*invocationGateError) Retryable() bool { return false }

// GenerateWithRequestTransform delegates the wrapper's current generation
// after applying transform to a private request copy. A nil request or
// transform passes through unchanged. Use Generate for independent requests.
func GenerateWithRequestTransform(ctx context.Context, llm LLM, req *Request, transform func(*Request)) iter.Seq2[*StreamEvent, error] {
	if req == nil || transform == nil {
		return Generate(ctx, llm, req)
	}
	transformed := CloneRequest(req)
	transform(transformed)
	if sdkctx.AllowsToolRepair(ctx, req) {
		ctx = sdkctx.WithToolRepair(ctx, transformed)
	}
	return Generate(ctx, llm, transformed)
}

// Generate observes each actual attempt, including unwrapped providers. Nested
// gates must implement InvocationTracker and delegate through Generate.
// Inline images in messages and tool results are validated on a private request
// snapshot, with MIME detected from content. Images exceeding a 2048-pixel edge
// or 4.5 MB of base64 are resized or re-encoded. Long images use at most eight
// overlapping crops with coordinate mappings. Processing is bounded to 32 MiB
// of source bytes and 64 Mi pixels; a process-local 64 MiB/128-entry derived
// cache expires after five minutes. Unprocessable images become text notices.
// Canonical messages and remote media references remain unchanged.
func Generate(ctx context.Context, llm LLM, req *Request) iter.Seq2[*StreamEvent, error] {
	if _, ok := llm.(InvocationTracker); ok {
		return llm.Generate(ctx, req)
	}
	allowToolRepair := sdkctx.AllowsToolRepair(ctx, req)
	admit, _ := ctx.Value(invocationAdmissionKey{}).(func(context.Context, *Request) error)
	observer, _ := ctx.Value(invocationObserverKey{}).(func(Invocation))
	start, _ := ctx.Value(invocationStartKey{}).(func(context.Context, Invocation, *Request) error)
	middleware, _ := ctx.Value(sdkctx.MiddlewareKey{}).(func(context.Context, Invocation, *Request, func(context.Context) error) error)
	dispatchGate, _ := ctx.Value(sdkctx.DispatchGateKey{}).(func() error)
	if admit == nil && observer == nil && start == nil && middleware == nil && dispatchGate == nil {
		return generatePrepared(ctx, llm, CloneRequest(req), allowToolRepair)
	}
	return func(yield func(*StreamEvent, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		if admit != nil {
			if err := admit(ctx, CloneRequest(req)); err != nil {
				yield(nil, &invocationGateError{cause: err})
				return
			}
		}
		prepared := CloneRequest(req)
		if err := prepareRequestImages(ctx, prepared); err != nil {
			yield(nil, err)
			return
		}
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		receipt := Invocation{ID: uuid.NewString(), Model: strings.TrimSpace(llm.Name()), StartedAt: time.Now()}
		if provider, ok := llm.(interface{ ProviderName() string }); ok {
			receipt.Provider = strings.TrimSpace(provider.ProviderName())
		}
		if start != nil {
			if err := start(ctx, receipt, CloneRequest(prepared)); err != nil {
				yield(nil, &invocationGateError{cause: err})
				return
			}
		}
		receipt.Outcome = "failed"
		usage := &invocationUsage{}
		attemptCtx := context.WithValue(ctx, invocationUsageKey{}, usage)
		var cause error
		stopped := false
		var invoked atomic.Bool
		defer func() {
			if !invoked.Load() {
				return
			}
			receipt.FinishedAt = time.Now()
			usage.mu.Lock()
			receipt.Usage = usage.latest
			usage.mu.Unlock()
			if errors.Is(cause, context.Canceled) || ctx.Err() != nil {
				receipt.Outcome = "cancelled"
			}
			if observer, _ := ctx.Value(invocationObserverKey{}).(func(Invocation)); observer != nil {
				observer(receipt)
			}
		}()
		dispatch := func(callCtx context.Context) error {
			if dispatchGate != nil {
				if err := dispatchGate(); err != nil {
					cause = &invocationGateError{cause: err}
					return cause
				}
			}
			if !invoked.CompareAndSwap(false, true) {
				return &invocationGateError{cause: errors.New("model continuation already consumed")}
			}
			attemptCtx = context.WithValue(callCtx, invocationUsageKey{}, usage)
			for event, err := range generateAttempt(attemptCtx, llm, prepared, allowToolRepair) {
				if event != nil && event.Response != nil {
					cloned := *event
					response := *event.Response
					response.InvocationID = receipt.ID
					cloned.Response = &response
					event = &cloned
					RecordInvocationUsage(attemptCtx, response.Usage)
					if receipt.Provider == "" {
						receipt.Provider = strings.TrimSpace(response.Provider)
					}
					if response.TurnComplete {
						receipt.Outcome = "completed"
					}
				}
				if err != nil {
					cause = err
					receipt.Outcome = "failed"
					return err
				}
				if !yield(event, err) {
					stopped = true
					return nil
				}
			}
			return cause
		}
		if middleware != nil {
			middlewareErr := middleware(attemptCtx, receipt, CloneRequest(prepared), dispatch)
			if !errors.Is(middlewareErr, cause) {
				cause = errors.Join(cause, middlewareErr)
			}
			if cause == nil && !invoked.Load() {
				cause = &invocationGateError{cause: errors.New("model middleware did not consume actual attempt")}
			}
		} else {
			cause = dispatch(attemptCtx)
		}
		if cause != nil && !stopped {
			yield(nil, cause)
		}

	}
}

// IsReported distinguishes an omitted measurement from an explicit zero. The
// nonzero fallback preserves providers written before Reported was introduced.
func (u Usage) IsReported() bool {
	return u.Reported || u.CacheWriteTokens != 0 || u.CacheWrite5mTokens != 0 || u.CacheWrite1hTokens != 0 || u.CachedInputTokensReported || u.CacheWriteTokensReported || u.CacheWrite5mTokensReported || u.CacheWrite1hTokensReported || u.PromptTokens != 0 || u.CachedInputTokens != 0 || u.CompletionTokens != 0 || u.ReasoningTokens != 0 || u.TotalTokens != 0 || u.CostMicros != 0
}
