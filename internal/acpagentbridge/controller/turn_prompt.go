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

func (m *Manager) promptControllerRun(
	ctx context.Context,
	run *controllerRun,
	prompt []json.RawMessage,
	contextTransfer session.ContextTransfer,
	contextSyncSeq uint64,
	contextFresh bool,
	req controller.TurnRequest,
) (session.ContextTransfer, uint64, bool, error) {
	attemptedContext := session.CloneContextTransfer(contextTransfer)
	attemptedContextSyncSeq := contextSyncSeq
	attemptedContextFresh := contextFresh
	reconnect := func() error {
		fresh, err := m.reconnectControllerRun(ctx, run)
		if fresh {
			// Retain the bootstrap even if configuration or binding publication
			// fails after creating the remote. The next Turn still needs it.
			attemptedContext = session.CloneContextTransfer(req.FreshContext)
			attemptedContextSyncSeq = req.ContextSyncSeq
			attemptedContextFresh = true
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
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
		}
	}
	if !ready {
		if req.ControllerTargetSessionID != "" {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, fmt.Errorf("the announcing ACP Session is unavailable")
		}
		if err := reconnect(); err != nil {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
		}
	}
	if req.CommitBinding != nil {
		if err := req.CommitBinding(ctx); err != nil {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
		}
	}
	submit := func() (bool, error) {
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
			result, err := run.promptParts(ctx, prompt, guard, accept, req.ControllerTargetSessionID)
			return result.Accepted, err
		}
		result, err := run.promptWithCollaboration(ctx, composeACPContextPrompt(prompt, attemptedContext), guard, accept)
		return result.Accepted, err
	}
	if accepted, err := submit(); err != nil {
		if client.DispatchMayHaveCommitted(err) {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: controller prompt outcome cannot be proven", err)
		}
		if req.ControllerTargetSessionID != "" || accepted || !isACPClientConnectionError(err) {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
		}
		if !client.SubmissionProvenNotStarted(err) {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: controller prompt outcome cannot be proven", err)
		}
		if reconnectErr := reconnect(); reconnectErr != nil {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, fmt.Errorf("%w; reconnect failed: %w", err, reconnectErr)
		}
		if req.CommitBinding != nil {
			if err := req.CommitBinding(ctx); err != nil {
				return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
			}
		}
		accepted, err = submit()
		if err != nil && (client.DispatchMayHaveCommitted(err) || (!accepted && !client.SubmissionProvenNotStarted(err))) {
			err = errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: retried controller prompt outcome cannot be proven", err)
		}
		return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
	}
	return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, nil
}
