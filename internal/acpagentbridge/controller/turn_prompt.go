package controller

import (
	"context"
	"encoding/json"
	"errors"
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
	ready := run.client == nil || (!run.client.PromptRouteRetired() && run.client.CollaborationReady())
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
		if req.PromptAdmission != nil {
			guard = req.PromptAdmission.Guard
		}
		result, err := run.promptWithCollaboration(ctx, composeACPContextPrompt(prompt, attemptedContext), guard)
		if result.Accepted && req.PromptAdmission != nil && req.PromptAdmission.Accepted != nil {
			recordErr := req.PromptAdmission.Accepted(context.WithoutCancel(ctx), req.TurnID)
			err = errors.Join(err, recordErr)
		}
		return result.Accepted, err
	}
	if accepted, err := submit(); err != nil {
		if accepted {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
		}
		if client.DispatchMayHaveCommitted(err) {
			return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: controller prompt outcome cannot be proven", err)
		}
		if !isACPClientConnectionError(err) {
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
		if !accepted && err != nil && (client.DispatchMayHaveCommitted(err) || !client.SubmissionProvenNotStarted(err)) {
			err = errorcode.Wrap(errorcode.UnknownOutcome, "internal/acpagentbridge/controller: retried controller prompt outcome cannot be proven", err)
		}
		return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err
	}
	return attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, nil
}
