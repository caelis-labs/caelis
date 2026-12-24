package acpbridge

import (
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

// PromptStop is a settled, non-successful ACP response. Only protocol constants
// and local diagnostics cross the boundary. A peer extension can contain
// arbitrary private data. The local codes "missing" and "unknown" describe
// unconfirmed outcomes and are never sent as ACP stop reasons.
type PromptStop struct {
	State      string
	StopReason string
	code       errorcode.Code
	message    string
}

func (s *PromptStop) Error() string             { return s.message }
func (s *PromptStop) ErrorCode() errorcode.Code { return s.code }

// ClassifyPromptStop is called only after transport and admission handling.
// A successful RPC is not necessarily a completed turn.
func ClassifyPromptStop(reason string, cancelRequested bool) *PromptStop {
	switch reason {
	case "end_turn":
		return nil
	case "cancelled":
		if cancelRequested {
			return &PromptStop{eventstream.LifecycleStateCancelled, reason, errorcode.Cancelled, "The request was cancelled."}
		}
		return &PromptStop{eventstream.LifecycleStateInterrupted, reason, errorcode.Interrupted, "The external agent cancelled the request before finishing."}
	case "max_tokens":
		return &PromptStop{eventstream.LifecycleStateFailed, reason, errorcode.ResourceExhausted, "The external agent reached its token limit."}
	case "max_turn_requests":
		return &PromptStop{eventstream.LifecycleStateFailed, reason, errorcode.ResourceExhausted, "The external agent reached its request limit for this turn."}
	case "refusal":
		return &PromptStop{eventstream.LifecycleStateFailed, reason, errorcode.FailedPrecondition, "The external agent declined the request."}
	case "":
		return &PromptStop{eventstream.LifecycleStateUnknown, "missing", errorcode.UnknownOutcome, "The external agent returned no stop reason. Completion is unconfirmed."}
	default:
		return &PromptStop{eventstream.LifecycleStateUnknown, "unknown", errorcode.UnknownOutcome, "The external agent returned an unrecognized stop reason. Completion is unconfirmed."}
	}
}

// PromptStopFromTerminal recovers a classified ACP outcome after Control
// serialization. Never use an untrusted lifecycle message as a diagnostic.
func PromptStopFromTerminal(env eventstream.Envelope) *PromptStop {
	if !eventstream.IsTurnTerminalLifecycle(env) || env.ErrorCode == "" {
		return nil
	}
	l := env.Lifecycle
	reason := l.StopReason
	if reason == "missing" {
		reason = ""
	}
	stop := ClassifyPromptStop(reason, l.State == eventstream.LifecycleStateCancelled)
	if stop == nil || stop.State != l.State || stop.code != env.ErrorCode || stop.StopReason != l.StopReason {
		return nil
	}
	return stop
}
