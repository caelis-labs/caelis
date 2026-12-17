package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/typesafe"
	"github.com/caelis-labs/caelis/internal/kernel"
	"github.com/google/uuid"
)

type guardianScreenMode uint8

const (
	guardianChoiceScreen guardianScreenMode = iota
	// Only isolated evaluations select this mode. A provider response can
	// never select a different decision procedure or trigger another call.
	guardianActionScreen
)

// The classifier evaluates one batch of questions.
// It shares Guardian's cancellation and settlement, but never retrieves tool
// evidence, waits for Tasks, initializes a query sandbox or generates a rationale.
func (r *guardianApprovalReviewer) runGuardianJudgment(ctx context.Context, req kernel.ApprovalReviewRequest, attempts *guardianInvocationCollector, trace *guardianScreenTrace) (kernel.ApprovalReviewResult, error) {
	if err := r.screenMode.validateOptions(req.Approval); err != nil {
		return kernel.ApprovalReviewResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resident, _, release, err := r.acquireResident(ctx, req.SessionRef)
	if err != nil {
		return kernel.ApprovalReviewResult{}, err
	}
	defer release()
	stop := context.AfterFunc(resident.ctx, cancel)
	defer stop()
	events, cursor, err := resident.projection.read(ctx, r.sessions, req.SessionRef)
	if err != nil {
		return kernel.ApprovalReviewResult{}, err
	}
	request, err := r.screenMode.request(req, events)
	if err != nil {
		var failure *guardianScreenError
		if errors.As(err, &failure) {
			return kernel.ApprovalReviewResult{}, err
		}
		return kernel.ApprovalReviewResult{}, &guardianScreenError{reason: "input_invalid", cause: err}
	}
	if err := ctx.Err(); err != nil {
		return kernel.ApprovalReviewResult{}, err
	}
	binding := guardianScreenBinding(req, cursor)
	trace.attempted = true
	trace.protocol = guardianScreenProtocol(req.Judgment)
	start := time.Now()
	response, err := req.Judgment.Evaluate(ctx, request)
	trace.evaluate = time.Since(start)
	outcome := "completed"
	if err != nil {
		outcome = "failed"
	}
	if ctx.Err() != nil {
		outcome = "cancelled"
		err = ctx.Err()
	}
	provider := ""
	if named, ok := req.Judgment.(interface{ ProviderName() string }); ok {
		provider = named.ProviderName()
	}
	attempts.collect(model.Invocation{ID: uuid.NewString(), Provider: provider, Model: firstNonEmpty(response.Model, req.Judgment.Name()), Outcome: outcome, Usage: model.Usage{Reported: response.Model != "", PromptTokens: response.Usage.InputTokens, CompletionTokens: response.Usage.OutputTokens, TotalTokens: response.Usage.InputTokens + response.Usage.OutputTokens}})
	if err != nil {
		reason := "provider_unavailable"
		var service *modelconfig.JudgmentHTTPError
		if errors.As(err, &service) {
			reason = "http_error"
			trace.httpStatus = service.StatusCode
		}
		return kernel.ApprovalReviewResult{}, &guardianScreenError{reason: reason, cause: err}
	}
	if binding != guardianScreenBinding(req, cursor) {
		return kernel.ApprovalReviewResult{}, &guardianScreenError{reason: "request_changed", cause: errors.New("approval changed during screening")}
	}
	selected, err := r.screenMode.selectOption(req, response)
	if err != nil {
		return kernel.ApprovalReviewResult{}, &guardianScreenError{reason: "judgment_inconclusive", cause: err, hint: newGuardianScreenHint(binding, err, response.Answers)}
	}
	return finalizeGuardianDecision(req.Approval, guardianReviewModelOutput{OptionID: selected.ID})
}

func (mode guardianScreenMode) selectOption(req kernel.ApprovalReviewRequest, response judgment.Response) (approval.Option, error) {
	if mode == guardianActionScreen {
		return guardianActionSelection(req, response)
	}
	return guardianScreenSelection(req, response)
}

func (mode guardianScreenMode) request(req kernel.ApprovalReviewRequest, events []*session.Event) (judgment.Request, error) {
	if err := mode.validateOptions(req.Approval); err != nil {
		return judgment.Request{}, err
	}
	state, err := mode.state(req, events)
	if err != nil {
		return judgment.Request{}, err
	}
	request := judgment.Request{State: state}
	if mode == guardianActionScreen {
		request.Questions = guardianActionQuestions()
	} else {
		options := make(map[string]approval.Option, len(req.Approval.Options))
		for _, option := range req.Approval.Options {
			options[option.ID] = option
		}
		request.Questions = guardianScreenQuestions(req.Judgment, options)
	}
	encoded, err := typesafe.EncodeRequest("", request)
	if err != nil {
		return judgment.Request{}, err
	}
	// A conservative byte bound also fits the provider's token budget for CJK.
	// Dropping earlier user constraints to fit would change approval semantics.
	if len(encoded) > 24000 {
		return judgment.Request{}, &guardianScreenError{reason: "input_budget", cause: fmt.Errorf("canonical evidence exceeds classifier input budget")}
	}
	return request, nil
}
