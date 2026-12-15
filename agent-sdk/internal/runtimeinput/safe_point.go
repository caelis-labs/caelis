package runtimeinput

import (
	"context"
	"errors"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// ErrSteered rejects an obsolete foreground generation before dispatch or
// before handing its tool proposals to the execution phase.
var ErrSteered = errors.New("runtime: user input superseded generation")

// GenerationGate orders actual dispatch and whole-batch release with input
// admission. Only the synchronous foreground Chat loop owns this registration.
type GenerationGate interface {
	BeginGeneration(interrupt context.CancelFunc) error
	EndGeneration()
	ReleaseToolBatch() error
}

// FinalSubmissionDrainer closes admission atomically with an empty final drain.
// It is not used between tool steps, when the current Turn must remain open.
type FinalSubmissionDrainer interface {
	DrainFinalSubmissions() ([]agent.Submission, error)
}

// SubmissionCommitter applies input hooks and persists one complete admission
// before returning its canonical model messages. A preceding published reply
// is committed together with the first admitted input, in that order.
type SubmissionCommitter interface {
	CommitSubmission(agent.Submission, *session.Event) ([]model.Message, error)
}

// ContextEditor exposes only guarded context commits at a model safe point.
// It never hands an extension a Store or execution fence.
type ContextEditor interface {
	ContextEditSource() (hook.ContextSource, error)
	CommitContextEdit(string, string, hook.ContextEdit, func(context.Context) (func(), error)) ([]*session.Event, error)
}
