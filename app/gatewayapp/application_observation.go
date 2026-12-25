package gatewayapp

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/internal/sandboxrouter"
)

// assembleObservationSnapshot projects a declared profile without starting
// its sandbox, provider, MCP service or execution Runtime.
func (a *workspaceConfigAssembler) assembleObservationSnapshot(ctx context.Context, active session.Session, sessions session.ManagedService) (*sessionRuntimeInstance, error) {
	if sessionvisibility.IsRetiredSession(active) {
		return a.activate(ctx, active, sessionRuntimeActivity{}, sessions, sessionprofile.Binding{})
	}
	binding, err := a.deps.authorities.sessionProfiles.BindingForActiveSession(ctx, active)
	if errors.Is(err, sessionprofile.ErrNotFound) {
		return a.activate(ctx, active, sessionRuntimeActivity{}, sessions, sessionprofile.Binding{})
	}
	if err != nil {
		return nil, err
	}
	workspace, err := canonicalSessionWorkspace(active)
	if err != nil {
		return nil, err
	}
	_, lookup, err := a.loadRuntimeModelSnapshot(ctx, active)
	if err != nil {
		return nil, err
	}
	mode := sessionPolicyMode(binding.Profile)
	backend := "none"
	if binding.Profile.Execution == "workspace-write" {
		selected := sandbox.Backend("")
		if binding.Profile.Permissions.Mode == "danger-full-access" {
			selected = sandbox.BackendHost
		}
		route, err := sandboxrouter.Current(selected)
		if err != nil {
			return nil, err
		}
		backend = string(route.Backend)
		if len(route.BackendCandidates) > 1 {
			backend = "auto"
		}
	}
	process := a.deps.processConfig.snapshot().runtime
	return &sessionRuntimeInstance{runtimeComposition: runtimeComposition{
		authorities: a.deps.authorities, sessions: sessions, workspace: workspace, lookup: lookup,
		activation: &sessionRuntimeActivation{modelCatalog: a.deps.modelCatalog, sessionRef: active.SessionRef},
		activeRuntime: stackRuntimeConfig{ContextWindow: process.ContextWindow, SkillDirs: process.SkillDirs,
			ApprovalMode: sessionprofile.EffectiveApprovalMode(binding.Profile), PolicyProfile: mode},
		sandbox: SandboxConfig{RequestedType: backend},
	}}, nil
}

func (s *runtimeComposition) applicationRuntimeState(ctx context.Context, binding sessionprofile.Binding) (SessionRuntimeState, error) {
	configuration, err := s.authorities.sessionProfiles.Configuration(ctx, binding.Scope, binding.SessionID)
	if err != nil {
		return SessionRuntimeState{}, err
	}
	if isACPModelProfile(configuration.Profile.Model) {
		return SessionRuntimeState{
			ModelID: configuration.Profile.Model, ModelAlias: configuration.Profile.Model,
			ReasoningEffort: configuration.Profile.ReasoningEffort, FastMode: configuration.Profile.ServiceTier == "priority",
			SessionMode: sessionprofile.EffectiveApprovalMode(binding.Profile), PolicyProfile: sessionPolicyMode(binding.Profile),
		}, nil
	}
	doc, err := s.authorities.store.LoadContext(ctx)
	if err != nil {
		return SessionRuntimeState{}, err
	}
	lookup, err := newModelLookupFromDocumentWithCatalog(doc, 0, s.authorities.modelCatalog)
	if err != nil {
		return SessionRuntimeState{}, err
	}
	configured, err := selectedModelConfig(lookup, configuration.Profile)
	if err != nil {
		return SessionRuntimeState{}, err
	}
	mode := sessionPolicyMode(binding.Profile)
	return SessionRuntimeState{ModelID: configured.ID, ModelAlias: configured.Alias,
		ReasoningEffort: configured.ReasoningEffort, FastMode: configuration.Profile.ServiceTier == "priority",
		SessionMode: sessionprofile.EffectiveApprovalMode(binding.Profile), PolicyProfile: mode}, nil
}

// applicationCompletionSkills uses the Application Skill catalog without
// starting MCP or activating the Session.
func (s *runtimeComposition) applicationCompletionSkills() (skill.Catalog, bool) {
	if s == nil || s.activation == nil || s.authorities.sessionProfiles == nil {
		return skill.Catalog{}, false
	}
	ctx := context.Background()
	binding, err := s.authorities.sessionProfiles.BindingForSession(ctx, s.activation.sessionRef.SessionID)
	if errors.Is(err, sessionprofile.ErrNotFound) {
		return skill.Catalog{}, false
	}
	if err != nil {
		return skill.Catalog{}, true
	}
	configuration, err := s.authorities.sessionProfiles.Configuration(ctx, binding.Scope, binding.SessionID)
	if err != nil {
		return skill.Catalog{}, true
	}
	contributions, err := s.resolveAvailableApplicationPlugins(configuration.Profile, applicationPluginPaths(s.authorities.storeDir, binding.SessionID, s.workspace.CWD), binding.PrincipalID)
	if err != nil {
		return skill.Catalog{}, true
	}
	catalog, _, _ := s.sessionSkills(configuration.Profile, contributions.SkillBundles...)
	return catalog, true
}
