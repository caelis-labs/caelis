package sdkctx

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// MiddlewareKey carries the SDK-owned continuation. Extension contexts omit it.
type MiddlewareKey struct{}

// DispatchGateKey carries Chat's optional func() error at the actual provider
// dispatch boundary, after request preparation and invocation middleware.
type DispatchGateKey struct{}

// ErrGenerationSteered cancels only the foreground request. A provider may
// return this cause, or wrap it in a more specific error such as UnknownOutcome.
// Only Chat decides whether the result permits continuing with new input.
var ErrGenerationSteered = errorcode.Wrap(errorcode.Cancelled, "model: generation superseded by user input", context.Canceled)

type toolRepairKey struct{}

// WithToolRepair binds pre-dispatch repair to one Chat request. The model
// invocation owner rebinds it to the private provider snapshot after cloning.
func WithToolRepair[T any](ctx context.Context, request *T) context.Context {
	return context.WithValue(ctx, toolRepairKey{}, request)
}

// AllowsToolRepair reports whether Chat will validate this exact request's
// proposals before dispatch. Auxiliary and independently generated requests
// do not inherit the capability from a parent attempt.
func AllowsToolRepair[T any](ctx context.Context, request *T) bool {
	bound, _ := ctx.Value(toolRepairKey{}).(*T)
	return request != nil && bound == request
}

type requestMessageTailKey struct{}

// WithRequestMessageTail marks how many messages extend an assembled request
// after its request-level instructions. It carries no model-visible content.
func WithRequestMessageTail(ctx context.Context, count int) context.Context {
	return context.WithValue(ctx, requestMessageTailKey{}, count)
}

// RequestMessageTail returns the number of messages appended after assembly.
func RequestMessageTail(ctx context.Context) int {
	count, _ := ctx.Value(requestMessageTailKey{}).(int)
	return count
}
