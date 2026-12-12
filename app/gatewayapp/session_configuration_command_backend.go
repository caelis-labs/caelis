package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	sdkcontroller "github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/controller"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func (s *runtimeComposition) executeSessionConfigurationCommand(
	ctx context.Context,
	action appserver.Action,
	request any,
) (appserver.CommandResult, error) {
	switch req := request.(type) {
	case appserver.SessionModeRequest:
		if action != appserver.ActionSessionApprovalMode {
			return sessionCommandResult(session.Session{}), sessionConfigurationRejected("unexpected approval-mode action")
		}
		return s.configureSessionApprovalMode(ctx, req)
	case appserver.SessionModelRequest:
		if action != appserver.ActionSessionModel {
			return sessionCommandResult(session.Session{}), sessionConfigurationRejected("unexpected model action")
		}
		return s.configureSessionModel(ctx, req)
	case appserver.SessionControllerModeRequest:
		if action != appserver.ActionSessionControllerMode {
			return sessionCommandResult(session.Session{}), sessionConfigurationRejected("unexpected controller-mode action")
		}
		return s.configureSessionControllerMode(ctx, req)
	case appserver.SessionPresentationModeRequest:
		if action != appserver.ActionSessionPresentationMode {
			return sessionCommandResult(session.Session{}), sessionConfigurationRejected("unexpected presentation-mode action")
		}
		return s.configureSessionPresentationMode(ctx, req)
	case appserver.SessionPresentationConfigRequest:
		if action != appserver.ActionSessionPresentationConfig {
			return sessionCommandResult(session.Session{}), sessionConfigurationRejected("unexpected presentation-config action")
		}
		return s.configureSessionPresentation(ctx, req)
	default:
		return appserver.CommandResult{}, sessionConfigurationRejected("invalid Session configuration request")
	}
}

func (s *runtimeComposition) configureSessionControllerMode(ctx context.Context, req appserver.SessionControllerModeRequest) (appserver.CommandResult, error) {
	active, err := s.checkSessionConfiguration(ctx, req.WriteBase)
	if err != nil {
		return sessionCommandResult(active), err
	}
	if err := s.processSecurityPosture().validateSessionModeMutation(); err != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	if active.Controller.Kind != session.ControllerKindACP {
		return sessionCommandResult(active), sessionConfigurationRejected("Session is not bound to an external ACP controller")
	}
	_, err = s.currentACPManager().SetControllerMode(ctx, controller.SetControllerModeRequest{
		SessionRef:              active.SessionRef,
		ExpectedControllerEpoch: req.ExpectedControllerEpoch,
		Mode:                    strings.TrimSpace(req.Mode),
		ConfigID:                strings.TrimSpace(req.ConfigID),
		Value:                   strings.TrimSpace(req.Value),
	})
	return s.finishACPConfiguration(ctx, active, "mode", err)
}

func (s *runtimeComposition) configureSessionApprovalMode(ctx context.Context, req appserver.SessionModeRequest) (appserver.CommandResult, error) {
	active, err := s.checkSessionConfiguration(ctx, req.WriteBase)
	if err != nil {
		return sessionCommandResult(active), err
	}
	if err := s.processSecurityPosture().validateSessionModeMutation(); err != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	mode, err := normalizeSessionMode(req.Mode)
	if err != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	updated, err := s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
		next := session.CloneState(state)
		if next == nil {
			next = map[string]any{}
		}
		next[kernel.StateCurrentApprovalMode] = mode
		return next, nil
	})
	return sessionCommandResult(updated), classifyControlBackendError(err)
}

func (s *runtimeComposition) configureSessionModel(ctx context.Context, req appserver.SessionModelRequest) (appserver.CommandResult, error) {
	active, err := s.checkSessionConfiguration(ctx, req.WriteBase)
	if err != nil {
		return sessionCommandResult(active), err
	}
	if req.Clear {
		if strings.TrimSpace(req.Model) != "" || strings.TrimSpace(req.ReasoningEffort) != "" || req.FastMode {
			return sessionCommandResult(active), sessionConfigurationRejected("cleared Session model request must not include model settings")
		}
		if active.Controller.Kind == session.ControllerKindACP {
			return sessionCommandResult(active), sessionConfigurationRejected("external ACP controller model cannot be cleared locally")
		}
		updated, clearErr := s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
			return withSessionModel(state, "", "", false), nil
		})
		return sessionCommandResult(updated), classifyControlBackendError(clearErr)
	}
	selected, found, selectionErr := s.resolveSessionModelProfile(ctx, req.Model, req.ReasoningEffort)
	if selectionErr != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(selectionErr)
	}
	if found {
		switch selected.Profile.Kind() {
		case modelprofile.BackendACP:
			if _, standard := selected.Profile.WireSpeed("standard"); req.FastMode || standard {
				speed := "standard"
				if req.FastMode {
					speed = "fast"
				}
				selected.Placement, err = selected.Profile.ApplySpeed(selected.Placement, speed)
				if err != nil {
					return sessionCommandResult(active), sessionConfigurationRejectedError(err)
				}
			}
			return s.configureSessionACPProfile(ctx, active, selected)
		case modelprofile.BackendProvider:
			return s.configureSessionProviderProfile(ctx, active, selected, req.FastMode)
		}
	}
	if active.Controller.Kind == session.ControllerKindACP && active.Controller.Placement.Kind == "" {
		if req.FastMode {
			return sessionCommandResult(active), sessionConfigurationRejected("external ACP controller model does not support fast mode")
		}
		// Compatibility for pre-ModelProfile ACP bindings. New product-owned ACP
		// controllers always switch through a frozen profile placement.
		return s.configureACPControllerModel(ctx, active, req)
	}
	return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("model profile %q is not configured", strings.TrimSpace(req.Model)))
}

func (s *runtimeComposition) configureSessionProviderProfile(
	ctx context.Context,
	active session.Session,
	selected resolvedSessionModelProfile,
	fastMode bool,
) (appserver.CommandResult, error) {
	var err error
	configured := selected.Config
	catalog := s.lookup
	if s.activation != nil && s.activation.modelCatalog != nil {
		catalog = s.activation.modelCatalog
	}
	if catalog == nil || s.lookup == nil {
		return sessionCommandResult(active), sessionConfigurationRejected("model catalog is unavailable")
	}
	reasoning := modelcatalog.NormalizeReasoningEffort(selected.Effort)
	if reasoning != "" && !modelconfig.SupportsReasoningEffort(configured, reasoning) {
		return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("model %q does not support reasoning effort %q", configured.ID, reasoning))
	}
	if fastMode && !modelconfig.SupportsSpeedMode(configured, "fast") {
		return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("model %q does not support fast mode", configured.ID))
	}
	// The App catalog decides whether a model may be selected. Once accepted,
	// install its hydrated configuration and matching placement profile into
	// this Runtime atomically with the durable Session selection. A later
	// explicit provider removal may revoke it for subsequent work.
	var finishPin func(bool)
	if s.activation != nil && s.activation.modelCatalog != nil {
		finishPin, err = s.beginPinnedModelSelection(ctx, configured)
		if err != nil {
			return sessionCommandResult(active), sessionConfigurationRejectedError(err)
		}
	}
	updateState := func(_ []*session.Event, state map[string]any) (map[string]any, error) {
		return withSessionModel(state, configured.ID, reasoning, fastMode), nil
	}
	var updated session.Session
	if active.Controller.Kind == session.ControllerKindACP {
		gateway := s.currentGateway()
		if gateway == nil {
			if finishPin != nil {
				finishPin(false)
			}
			return sessionCommandResult(active), sessionConfigurationRejected("Session Runtime is unavailable")
		}
		updated, err = gateway.HandoffController(ctx, kernel.HandoffControllerRequest{
			SessionRef:              active.SessionRef,
			ExpectedRevision:        &active.Revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
			Kind:                    session.ControllerKindKernel,
			Source:                  "model_profile_selection",
			Reason:                  "user selected provider model profile",
			StateUpdate:             updateState,
		})
	} else {
		updated, err = s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
			return updateState(nil, state)
		})
	}
	if finishPin != nil {
		finishPin(err == nil || session.IsCommitted(err))
	}
	return sessionCommandResult(updated), classifyControlBackendError(err)
}

func (s *runtimeComposition) configureSessionACPProfile(
	ctx context.Context,
	active session.Session,
	selected resolvedSessionModelProfile,
) (appserver.CommandResult, error) {
	gateway := s.currentGateway()
	if gateway == nil {
		return sessionCommandResult(active), sessionConfigurationRejected("Session Runtime is unavailable")
	}
	finishPin, err := s.beginPinnedACPSelection(ctx, selected.Placement)
	if err != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	updated, err := gateway.HandoffController(ctx, kernel.HandoffControllerRequest{
		SessionRef:              active.SessionRef,
		ExpectedRevision:        &active.Revision,
		ExpectedControllerEpoch: active.Controller.EpochID,
		Kind:                    session.ControllerKindACP,
		Agent:                   selected.Placement.Agent,
		Placement:               selected.Placement,
		Source:                  "model_profile_selection",
		Reason:                  "user selected ACP model profile",
		StateUpdate: func(_ []*session.Event, state map[string]any) (map[string]any, error) {
			return withSessionModel(state, "", "", false), nil
		},
	})
	finishPin(err == nil || session.IsCommitted(err))
	return sessionCommandResult(updated), classifyControlBackendError(err)
}

func (s *runtimeComposition) configureACPControllerModel(
	ctx context.Context,
	active session.Session,
	req appserver.SessionModelRequest,
) (appserver.CommandResult, error) {
	_, err := s.currentACPManager().SetControllerModel(ctx, controller.SetControllerModelRequest{
		SessionRef:              active.SessionRef,
		ExpectedControllerEpoch: req.ExpectedControllerEpoch,
		Model:                   strings.TrimSpace(req.Model),
		ReasoningEffort:         strings.TrimSpace(req.ReasoningEffort),
	})
	return s.finishACPConfiguration(ctx, active, "model", err)
}

func (s *runtimeComposition) finishACPConfiguration(ctx context.Context, active session.Session, selection string, err error) (appserver.CommandResult, error) {
	if err != nil {
		if controller.ConfigurationEffectStarted(err) {
			return sessionCommandResult(active), appserver.NewOutcomeError(appserver.OutcomeUnknown, err)
		}
		if errors.Is(err, sdkcontroller.ErrNotActive) {
			return sessionCommandResult(active), sessionConfigurationRejected("active ACP controller Runtime is unavailable")
		}
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	// A successful remote mutation still consumes the observed revision. Its
	// live value belongs to the controller and the receipt to the command ledger.
	updated, stateErr := s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
		next := session.CloneState(state)
		clearLegacyControllerSelection(next)
		return next, nil
	})
	return sessionCommandResult(updated), classifyACPSelectionStateError(selection, stateErr)
}

func classifyACPSelectionStateError(selection string, err error) error {
	if err == nil || session.IsCommitted(err) {
		return nil
	}
	return appserver.NewOutcomeError(
		appserver.OutcomeUnknown,
		fmt.Errorf("gatewayapp: ACP %s changed but durable Session selection could not be proven: %w", strings.TrimSpace(selection), err),
	)
}

func (s *runtimeComposition) configureSessionPresentationMode(ctx context.Context, req appserver.SessionPresentationModeRequest) (appserver.CommandResult, error) {
	active, err := s.checkSessionConfiguration(ctx, req.WriteBase)
	if err != nil {
		return sessionCommandResult(active), err
	}
	if err := s.processSecurityPosture().validateSessionModeMutation(); err != nil {
		return sessionCommandResult(active), sessionConfigurationRejectedError(err)
	}
	resolved := s.resolvedSessionAssembly()
	mode, ok := assembly.LookupMode(resolved, req.Mode)
	if !ok {
		return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("presentation mode %q is not declared", strings.TrimSpace(req.Mode)))
	}
	updated, err := s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
		return assembly.SetCurrentModeID(state, mode.ID), nil
	})
	return sessionCommandResult(updated), classifyControlBackendError(err)
}

func (s *runtimeComposition) configureSessionPresentation(ctx context.Context, req appserver.SessionPresentationConfigRequest) (appserver.CommandResult, error) {
	active, err := s.checkSessionConfiguration(ctx, req.WriteBase)
	if err != nil {
		return sessionCommandResult(active), err
	}
	configID := strings.TrimSpace(req.ConfigID)
	if isReservedPresentationConfigID(configID) {
		return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("presentation config %q requires its dedicated command", configID))
	}
	resolved := s.resolvedSessionAssembly()
	option, ok := assembly.LookupConfigSelectOption(resolved, configID, req.Value)
	if !ok {
		return sessionCommandResult(active), sessionConfigurationRejected(fmt.Sprintf("presentation config %q value %q is not declared", configID, strings.TrimSpace(req.Value)))
	}
	updated, err := s.updateSessionStateAtRevision(ctx, active.SessionRef, active.Revision, func(state map[string]any) (map[string]any, error) {
		return assembly.SetCurrentConfigValue(state, configID, option.Value), nil
	})
	return sessionCommandResult(updated), classifyControlBackendError(err)
}

func (s *runtimeComposition) checkSessionConfiguration(ctx context.Context, base appserver.WriteBase) (session.Session, error) {
	active, err := s.checkControlCommandCAS(ctx, base)
	if err != nil {
		return active, classifyControlBackendError(err)
	}
	expectedEpoch := strings.TrimSpace(base.ExpectedControllerEpoch)
	actualEpoch := strings.TrimSpace(active.Controller.EpochID)
	if expectedEpoch != actualEpoch {
		return active, classifyControlBackendError(fmt.Errorf(
			"gatewayapp: expected controller epoch %q, actual %q: %w",
			expectedEpoch, actualEpoch, session.ErrRevisionConflict,
		))
	}
	if gateway := s.currentGateway(); gateway != nil {
		if _, ok := gateway.ActiveTurn(strings.TrimSpace(active.SessionID)); ok {
			return active, sessionConfigurationConflict(errors.New("gatewayapp: Session configuration cannot change while a Turn is active"))
		}
	}
	return active, nil
}

func (s *runtimeComposition) resolvedSessionAssembly() assembly.ResolvedAssembly {
	if s == nil {
		return assembly.ResolvedAssembly{}
	}
	s.mu.RLock()
	resolved := assembly.CloneResolvedAssembly(s.activeRuntime.Assembly)
	s.mu.RUnlock()
	return resolved
}

func isReservedPresentationConfigID(configID string) bool {
	switch strings.ToLower(strings.TrimSpace(configID)) {
	case "mode", "model", "reasoning_effort":
		return true
	default:
		return false
	}
}

func sessionConfigurationRejected(detail string) error {
	return sessionConfigurationRejectedError(errorcode.New(errorcode.InvalidArgument, "gatewayapp: "+strings.TrimSpace(detail)))
}

func sessionConfigurationRejectedError(err error) error {
	if errorcode.CodeOf(err) == errorcode.Unknown {
		err = errorcode.Wrap(errorcode.FailedPrecondition, "gatewayapp: Session configuration rejected", err)
	}
	return appserver.NewOutcomeError(appserver.OutcomeRejected, err)
}

func sessionConfigurationConflict(err error) error {
	if errorcode.CodeOf(err) == errorcode.Unknown {
		err = errorcode.Wrap(errorcode.Conflict, "gatewayapp: Session configuration conflict", err)
	}
	return appserver.NewOutcomeError(appserver.OutcomeConflicted, err)
}
