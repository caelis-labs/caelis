package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Controller options come from the live ACP connection. Earlier Hosts also
// copied request values into Session state. Drop only those private copies
// on the next selection change; never infer a binding or replay a command
// from them. Remove this cleanup when pre-retirement Sessions age out.
func clearLegacyControllerSelection(state map[string]any) {
	delete(state, "gateway.controller_config_epoch")
	delete(state, "gateway.controller_config_model")
	delete(state, "gateway.controller_config_reasoning_effort")
	delete(state, "gateway.controller_config_mode")
	delete(state, "gateway.controller_config_operation_id")
}

// withSessionModel replaces the provider override as a unit for selections,
// handoffs and recovery. An explicit false overrides a fast Host default;
// clearing the selection restores inheritance of all three values.
func withSessionModel(state map[string]any, modelID, effort string, fast bool) map[string]any {
	next := session.CloneState(state)
	clearLegacyControllerSelection(next)
	if modelID == "" {
		delete(next, kernel.StateCurrentModelAlias)
		delete(next, kernel.StateCurrentReasoningEffort)
		delete(next, kernel.StateCurrentModelFastMode)
		return next
	}
	if next == nil {
		next = make(map[string]any)
	}
	next[kernel.StateCurrentModelAlias] = modelID
	next[kernel.StateCurrentModelFastMode] = fast
	if effort == "" {
		delete(next, kernel.StateCurrentReasoningEffort)
	} else {
		next[kernel.StateCurrentReasoningEffort] = effort
	}
	return next
}

// updateSessionStateAtRevision applies the change against the revision
// observed at the AppServer boundary. Never upgrade a stale caller's intent.
func (s *runtimeComposition) updateSessionStateAtRevision(
	ctx context.Context,
	ref session.SessionRef,
	expectedRevision uint64,
	update func(map[string]any) (map[string]any, error),
) (session.Session, error) {
	if s == nil || s.sessions == nil {
		return session.Session{}, fmt.Errorf("gatewayapp: sessions service unavailable")
	}
	return s.sessions.UpdateState(ctx, session.UpdateStateRequest{
		SessionRef:       ref,
		ExpectedRevision: &expectedRevision,
		MutationGuard:    session.ControlMutationGuard(session.ControlMutationPurposeConfiguration),
		Update:           update,
	})
}

// SessionRuntimeState returns the current per-session selection. Ordinary
// Sessions use state overrides; Application Sessions use their desired profile
// and creation-bound policy. Application Configuration.LastRequest separately
// identifies the exact snapshot last admitted to a model request.
func (s *runtimeComposition) SessionRuntimeState(ctx context.Context, ref session.SessionRef) (SessionRuntimeState, error) {
	if s == nil || s.sessions == nil {
		return SessionRuntimeState{}, fmt.Errorf("gatewayapp: sessions service unavailable")
	}
	if s.authorities.sessionProfiles != nil {
		binding, err := s.authorities.sessionProfiles.BindingForSession(ctx, ref.SessionID)
		if err == nil {
			return s.applicationRuntimeState(ctx, binding)
		}
		if !errors.Is(err, sessionprofile.ErrNotFound) {
			return SessionRuntimeState{}, err
		}
	}
	state, err := s.sessions.SnapshotState(ctx, ref)
	if err != nil {
		return SessionRuntimeState{}, err
	}
	modelRef := kernel.CurrentModelAlias(state)
	modelID := ""
	modelAlias := ""
	if s.lookup != nil && modelRef != "" {
		if cfg, ok := s.lookup.Config(modelRef); ok {
			modelID = cfg.ID
			modelAlias = cfg.Alias
		}
	}
	runtimeConfig := s.runtimeProcessSnapshot().runtime
	fastMode := runtimeConfig.ModelFastMode
	if selected, ok := kernel.CurrentModelFastMode(state); ok {
		fastMode = selected
	} else if modelRef != "" {
		fastMode = false
	}
	securityPosture := resolveProcessSecurityPosture(runtimeConfig)
	sessionMode := kernel.CurrentSessionModeOrDefault(state, runtimeConfig.ApprovalMode)
	effectivePolicyProfile := firstNonEmpty(kernel.CurrentPolicyProfile(state), policy.NormalizeModeName(runtimeConfig.PolicyProfile))
	if securityPosture.FullAccessMode {
		sessionMode = securityPosture.DisplayMode
		effectivePolicyProfile = securityPosture.PolicyMode
	}
	return SessionRuntimeState{
		ModelID:         modelID,
		ModelAlias:      modelAlias,
		ReasoningEffort: kernel.CurrentReasoningEffort(state),
		FastMode:        fastMode,
		SessionMode:     sessionMode,
		PolicyProfile:   effectivePolicyProfile,
	}, nil
}

func normalizeSessionMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "manual":
		return "manual", nil
	case "", "auto", "auto-review", "auto_review", "autoreview":
		return "auto-review", nil
	default:
		return "", fmt.Errorf("gatewayapp: unknown session mode %q", strings.TrimSpace(mode))
	}
}

func normalizeSessionModeOrDefault(mode string) string {
	normalized, err := normalizeSessionMode(mode)
	if err != nil {
		return "auto-review"
	}
	return normalized
}
