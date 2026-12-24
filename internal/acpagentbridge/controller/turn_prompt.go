package controller

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
)

type controllerPromptAttempt struct {
	context  session.ContextTransfer
	syncSeq  uint64
	fresh    bool
	response client.PromptResponse
}

func (m *Manager) promptControllerRun(
	ctx context.Context,
	run *controllerRun,
	prompt []json.RawMessage,
	contextTransfer session.ContextTransfer,
	contextSyncSeq uint64,
	contextFresh bool,
	req controller.TurnRequest,
) (controllerPromptAttempt, error) {
	attempt := controllerPromptAttempt{context: session.CloneContextTransfer(contextTransfer), syncSeq: contextSyncSeq, fresh: contextFresh}
	reconnect := func() error {
		fresh, err := m.reconnectControllerRun(ctx, run)
		if fresh {
			// Retain the bootstrap even if configuration or binding publication
			// fails after creating the remote. The next Turn still needs it.
			attempt.context = session.CloneContextTransfer(req.FreshContext)
			attempt.syncSeq = req.ContextSyncSeq
			attempt.fresh = true
		}
		return err
	}
	run.mu.Lock()
	ready := run.reconnectConfig == nil && (run.client == nil || (!run.client.PromptRouteRetired() && run.client.CollaborationReady()))
	current := run.cfg.SessionSetupCurrent
	run.mu.Unlock()
	if current != nil && ready {
		var err error
		ready, err = current(ctx)
		if err != nil {
			return attempt, err
		}
	}
	if !ready {
		if req.ControllerTargetSessionID != "" {
			return attempt, fmt.Errorf("the announcing ACP Session is unavailable")
		}
		if err := reconnect(); err != nil {
			return attempt, err
		}
	}
	if req.CommitBinding != nil {
		if err := req.CommitBinding(ctx); err != nil {
			return attempt, err
		}
	}
	submit := func() (client.PromptResponse, error) {
		var guard func(context.Context) (func(), error)
		var accept func() error
		if admission := req.PromptAdmission; admission != nil {
			guard = admission.Guard
			if admission.Accepted != nil {
				accept = func() error {
					return admission.Accepted(context.WithoutCancel(ctx), req.TurnID)
				}
			}
		}
		if req.ControllerTargetSessionID != "" {
			return run.promptParts(ctx, prompt, guard, accept, req.ControllerTargetSessionID)
		}
		return run.promptWithCollaboration(ctx, composeACPContextPrompt(prompt, attempt.context), guard, accept)
	}
	result, err := submit()
	if err != nil {
		if client.DispatchMayHaveCommitted(err) {
			return attempt, errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: controller prompt outcome cannot be proven", err)
		}
		if req.ControllerTargetSessionID != "" || result.Accepted || !isACPClientConnectionError(err) {
			return attempt, err
		}
		if !client.SubmissionProvenNotStarted(err) {
			return attempt, errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: controller prompt outcome cannot be proven", err)
		}
		if reconnectErr := reconnect(); reconnectErr != nil {
			return attempt, fmt.Errorf("%w; reconnect failed: %w", err, reconnectErr)
		}
		if req.CommitBinding != nil {
			if err := req.CommitBinding(ctx); err != nil {
				return attempt, err
			}
		}
		result, err = submit()
		if err != nil && (client.DispatchMayHaveCommitted(err) || (!result.Accepted && !client.SubmissionProvenNotStarted(err))) {
			err = errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: retried controller prompt outcome cannot be proven", err)
		}
	}
	attempt.response = result
	return attempt, err
}
