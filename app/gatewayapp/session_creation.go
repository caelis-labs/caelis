package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

func (b *controlCommandBackend) createSession(ctx context.Context, principal appserver.Principal, req appserver.CreateSessionRequest) (appserver.CommandResult, error) {
	s := b.composition
	runtimes := b.runtimeRegistry()
	if runtimes != nil {
		activationCtx, unlock, err := runtimes.lockActivation(ctx)
		if err != nil {
			return appserver.CommandResult{}, classifyControlPreDispatchError(err)
		}
		defer unlock()
		ctx = activationCtx
	}
	start := session.StartSessionRequest{
		AppName: s.authorities.appName, UserID: strings.TrimSpace(principal.ID),
		PreferredSessionID: strings.TrimSpace(req.PreferredSessionID), Title: strings.TrimSpace(req.Title),
		Metadata: req.Metadata, ExecutionConfig: req.ExecutionConfig,
	}
	requested := session.WorkspaceRef{Key: req.WorkspaceKey, CWD: req.CWD}
	var binding sessionprofile.Binding
	if req.Profile != nil {
		intent, admitted := appserver.OperationIntentFromContext(ctx)
		if !admitted || intent.OperationID != req.OperationID {
			return appserver.CommandResult{}, appserver.ErrUnauthorized
		}
		scope, err := appserver.SessionScope(principal)
		if err != nil {
			return appserver.CommandResult{}, err
		}
		id := sessionprofile.SessionID(scope, req.OperationID)
		existing, err := s.sessions.Session(ctx, session.SessionRef{SessionID: id})
		switch {
		case err == nil:
			// A retained Session may outlive the operation ledger. Its original
			// result must be recovered before resolving today's workspace or model.
			if existing.UserID != scope.PrincipalID || existing.Metadata[sessionprofile.CreationDigestMetadataKey] != intent.Digest {
				return appserver.CommandResult{}, appserver.NewOutcomeError(appserver.OutcomeConflicted, appserver.ErrOperationConflict)
			}
			if original, proven, err := b.recoverProfileCreation(ctx, principal, intent); proven && err == nil {
				return original, nil
			}
			return sessionCommandResult(existing), appserver.NewOutcomeError(appserver.OutcomeUnknown, errors.New("creation has no complete immutable profile evidence"))
		case !errors.Is(err, session.ErrSessionNotFound):
			return appserver.CommandResult{}, classifyControlPreDispatchError(err)
		}

		profile, controller, err := s.prepareSessionProfile(ctx, scope, *req.Profile)
		if err != nil {
			return appserver.CommandResult{}, classifyControlPreDispatchError(err)
		}
		binding = sessionprofile.Binding{Scope: scope, SessionID: id, Profile: profile, CreationDigest: intent.Digest}
		requested.CWD = profile.Workspace.CWD
		start.PreferredSessionID, start.Controller = id, controller
		start.ExecutionConfig = profile.ExecutionConfig
		// Store schema 5 is still readable by v0.92.1. Keep its profile
		// activation marker until older schema-5 Hosts can no longer open it.
		start.Metadata = map[string]any{
			sessionvisibility.MetadataSystemManagedAgent: "application",
			sessionprofile.CreationDigestMetadataKey:     intent.Digest,
		}
	} else if principal.HasRole(appserver.RoleACPIngress) {
		start.Controller = initialKernelControllerBinding("acp_ingress")
	} else {
		controller, err := s.initialSessionController(ctx)
		if err != nil {
			return appserver.CommandResult{}, classifyControlBackendError(err)
		}
		start.Controller = controller
	}
	if start.ExecutionConfig != nil && start.Controller.Kind == session.ControllerKindACP {
		return appserver.CommandResult{}, classifyControlPreDispatchError(
			errorcode.New(errorcode.Unsupported, "gatewayapp: native execution configuration is unavailable for an ACP-controlled Session"))
	}
	if err := sandbox.ValidateExecutionConfig(start.ExecutionConfig); err != nil {
		return appserver.CommandResult{}, classifyControlPreDispatchError(
			errorcode.Wrap(errorcode.InvalidArgument, "gatewayapp: invalid Session execution configuration", err))
	}
	var err error
	if runtimes == nil {
		start.Workspace, err = canonicalWorkspaceRef(requested, s.workspace)
	} else {
		start.Workspace, err = runtimes.resolveCreateWorkspaceLocked(ctx, principal, requested, start.PreferredSessionID)
	}
	if err != nil {
		return appserver.CommandResult{}, classifyControlPreDispatchError(err)
	}
	if req.Profile != nil {
		effectiveProfile := binding.Profile
		effectiveProfile.Workspace.CWD = start.Workspace.CWD
		if err := s.validateApplicationProfile(ctx, effectiveProfile); err != nil {
			return appserver.CommandResult{}, classifyControlPreDispatchError(err)
		}
		if _, _, err := applicationWorkspaceAccess(binding.Profile.Workspace.Access, start.Workspace.CWD); err != nil {
			return appserver.CommandResult{}, classifyControlPreDispatchError(err)
		}
		// Store canonical paths for explicit grants. The Session owns the
		// effective directory even when the immutable profile omitted CWD.
		if requested.CWD != "" {
			binding.Profile.Workspace.CWD = start.Workspace.CWD
		}
	}
	active, err := s.sessions.StartSession(ctx, start)
	result := sessionCommandResult(active)
	if errors.Is(err, session.ErrInvalidSession) {
		return result, classifyControlPreDispatchError(err)
	}
	if err != nil && !session.IsCommitted(err) {
		return result, classifyControlBackendError(err)
	}
	if active.SessionID == "" {
		return result, appserver.NewOutcomeError(appserver.OutcomeUnknown, errors.Join(err, errors.New("gatewayapp: Session creation did not return a durable identity")))
	}
	// The durable workspace already exists even if profile binding creation
	// reports an error. Keep its coordinate reserved in this Host.
	var workspaceErr error
	if runtimes != nil {
		workspaceErr = runtimes.bindCreatedWorkspaceLocked(active, start.Workspace)
	}
	if req.Profile != nil {
		revision := active.Revision
		binding.CreationRevision = &revision
		if err := s.authorities.sessionProfiles.PutBinding(ctx, binding); err != nil {
			return result, appserver.NewOutcomeError(appserver.OutcomeUnknown, fmt.Errorf("gatewayapp: Session created but profile binding failed: %w", err))
		}
	}
	if workspaceErr != nil {
		return result, appserver.NewOutcomeError(appserver.OutcomeUnknown, workspaceErr)
	}
	if err != nil {
		// A post-commit index failure can leave the journal durable but the
		// Session not yet addressable. Do not advertise a usable Session until
		// the canonical lookup can actually read the committed identity.
		if _, readErr := s.sessions.Session(ctx, active.SessionRef); readErr != nil {
			return result, appserver.NewOutcomeError(appserver.OutcomeUnknown, errors.Join(err, readErr))
		}
	}
	if req.Profile == nil {
		s.primeControlSession(ctx, appserver.ActionSessionCreate, &result)
	}
	return result, nil
}

func (s *runtimeComposition) prepareSessionProfile(ctx context.Context, scope sessionprofile.Scope, profile sessionprofile.Profile) (sessionprofile.Profile, session.ControllerBinding, error) {
	if err := s.authorities.sessionProfiles.CheckActive(ctx, scope); err != nil {
		return sessionprofile.Profile{}, session.ControllerBinding{}, err
	}
	if err := sessionprofile.ValidateNewProfile(profile); err != nil {
		return sessionprofile.Profile{}, session.ControllerBinding{}, err
	}
	profile.Workspace.Access = append([]sessionprofile.WorkspaceAccess(nil), profile.Workspace.Access...)
	for i := range profile.Workspace.Access {
		resolved, err := workspaceidentity.CanonicalDirectory(profile.Workspace.Access[i].Path)
		if err != nil {
			return sessionprofile.Profile{}, session.ControllerBinding{}, err
		}
		profile.Workspace.Access[i].Path = resolved
	}
	if err := validateApplicationExecutionPlatform(profile.Execution); err != nil {
		return sessionprofile.Profile{}, session.ControllerBinding{}, err
	}
	controller := initialKernelControllerBinding("session_profile")
	if isACPModelProfile(profile.Model) {
		frozen, err := s.resolveProfileACPController(ctx, profile)
		if err != nil {
			return sessionprofile.Profile{}, session.ControllerBinding{}, err
		}
		controller = dormantACPControllerBinding(frozen, "session_profile", time.Now())
	}
	return profile, controller, nil
}

// Keep product-owned metadata and Session IDs reserved, including legacy
// namespaces whose identities remain in the operation ledger.
func reservedSessionCreation(req appserver.CreateSessionRequest) bool {
	id := strings.TrimSpace(req.PreferredSessionID)
	_, digestPresent := req.Metadata[sessionprofile.CreationDigestMetadataKey]
	metadata := session.Session{Metadata: req.Metadata}
	return sessionvisibility.HasLegacyApplicationMarker(req.Metadata) ||
		sessionvisibility.IsAttachedParticipantSession(metadata) || sessionvisibility.IsRetiredSession(metadata) ||
		req.Metadata[sessionprofile.StateKey] != nil || digestPresent ||
		req.Metadata["control_bot_id"] != nil || strings.HasPrefix(id, "application-") || strings.HasPrefix(id, "profile-") ||
		strings.HasPrefix(id, "bot-chat-") || strings.HasPrefix(id, "bot-work-")
}
