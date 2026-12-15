package runtime

import (
	"context"
	"fmt"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type compactionReplayKey struct{}

// Once an input is durable, reassemble before deciding whether another
// prefix is needed. Only a provider rejection uses overflow retreat.
type compactionReplay struct {
	kind   compactionRecoveryKind
	inputs []*session.Event
}

type compactionRecoveryKind string

const (
	compactionRecoveryKindWatermark      compactionRecoveryKind = "watermark"
	compactionRecoveryKindRetryExhausted compactionRecoveryKind = "retry_exhausted"
	compactionRecoveryKindOverflow       compactionRecoveryKind = "overflow"
)

type compactionRecovery struct {
	kind     compactionRecoveryKind
	decision autoCompactDecision
	cause    error
}

type compactionFailureError struct {
	cause error
}

func (e *compactionFailureError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *compactionFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func compactionRecoveryFromError(err error) (compactionRecovery, bool) {
	if decision, ok := autoCompactRequired(err); ok {
		kind := decision.Kind
		if kind == "" {
			kind = compactionRecoveryKindWatermark
		}
		return compactionRecovery{kind: kind, decision: decision, cause: err}, true
	}
	if model.IsContextOverflow(err) {
		return compactionRecovery{kind: compactionRecoveryKindOverflow, cause: err}, true
	}
	return compactionRecovery{}, false
}

func (r *Runtime) recoverByCompacting(
	ctx context.Context,
	ref session.SessionRef,
	turnID string,
	req agent.RunRequest,
	recovery compactionRecovery,
	currentTurnInputs []*session.Event,
	sink *runner,
) (compactionProgress, bool, error) {
	if recovery.decision.Release != nil {
		defer recovery.decision.Release()
	}
	if recovery.decision.Validate != nil {
		ctx = context.WithValue(ctx, checkpointValidationKey{}, recovery.decision.Validate)
	} else if req.AgentSpec.ResolveModelRequest != nil {
		// An overflow outside the gated model has no captured dynamic catalog.
		// Do not infer authority from the unresolved bootstrap AgentSpec.
		return compactionProgress{}, false, fmt.Errorf("agent-sdk/runtime: dynamic compaction recovery requires request authority")
	}
	switch recovery.kind {
	case compactionRecoveryKindWatermark, compactionRecoveryKindRetryExhausted:
		return r.compactAfterModelRequestWatermark(ctx, ref, turnID, recovery.decision, sink)
	case compactionRecoveryKindOverflow:
		return r.compactAfterOverflow(ctx, ref, turnID, req, recovery.decision, currentTurnInputs, recovery.cause, sink)
	default:
		return compactionProgress{}, false, fmt.Errorf("agent-sdk/runtime: unknown compaction recovery kind %q", recovery.kind)
	}
}

func (r compactionRecovery) noProgressError(cause error) error {
	switch r.kind {
	case compactionRecoveryKindWatermark:
		return fmt.Errorf("agent-sdk/runtime: model-request watermark recovery made no durable compact progress: %w", cause)
	case compactionRecoveryKindRetryExhausted:
		return fmt.Errorf("agent-sdk/runtime: high-water retry exhaustion recovery made no durable compact progress: %w", cause)
	case compactionRecoveryKindOverflow:
		return fmt.Errorf("agent-sdk/runtime: context overflow recovery made no durable compact progress: %w", cause)
	default:
		return fmt.Errorf("agent-sdk/runtime: compaction recovery %q made no durable compact progress: %w", r.kind, cause)
	}
}
