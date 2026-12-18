package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/policy/presets"
	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/promptassembly"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/sandboxpolicy"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/skilldiscovery"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/experimental"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/control/toolpolicy"
	acpassembly "github.com/caelis-labs/caelis/internal/acpagentbridge/assembly"
	"github.com/caelis-labs/caelis/internal/acpbridge"
	"github.com/caelis-labs/caelis/internal/controlplane"
	kernelimpl "github.com/caelis-labs/caelis/internal/kernel"
)

// buildInitialGatewayRuntime constructs the root or detached Session Runtime
// exactly once from its fixed configuration snapshot. Host configuration
// mutations never call this method.
func (s *runtimeComposition) buildInitialGatewayRuntime(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("gatewayapp: stack is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	oldGateway := s.gateway
	sandboxCfg := s.sandbox
	s.mu.RUnlock()
	runtimeCfg := s.runtimeProcessSnapshot().runtime

	if oldGateway != nil {
		return errors.New("gatewayapp: Runtime is already initialized")
	}
	plan, err := s.loadGatewayBuildPlan(ctx, sandboxCfg, runtimeCfg)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bundle, err := s.buildGatewayRuntime(ctx, plan)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		bundle.Close()
		return err
	}
	return s.installGatewayRuntimeBundle(oldGateway, bundle)
}

// effectiveSessionConfig contains the selected tools, execution grants and
// activation inputs. A scope can additionally pin directories, check source
// authority and supply request revisions. It never constructs a Runtime.
type effectiveSessionConfig struct {
	Scope               *sessionRevisions
	Profile             sessionprofile.Profile
	SandboxConfig       SandboxConfig
	RuntimeConfig       stackRuntimeConfig
	Plugins             plugin.Contributions
	NativeConfiguration *sessionprofile.Configuration
	MCPServers          []mcp.ServerSpec
	ReleasePluginCache  func() error
}

type gatewayRuntimeBundle struct {
	Guardian           *guardianApprovalReviewer
	Gateway            *kernelimpl.Gateway
	Exec               sandbox.Runtime
	Engine             *runtime.Runtime
	IdleCompaction     *idleCompactionCoordinator
	Placement          controlplane.PlacementExecutor
	ACPControlPlane    *acpassembly.ControlPlane
	MCP                *mcp.Manager
	CloseCapabilities  func()
	CapabilityStatus   func(uint64) sessionprofile.MCPStatus
	CapabilityRefresh  func(context.Context, string, string) error
	CapabilityUpdated  func(context.Context, sessionprofile.Configuration)
	RuntimeConfig      stackRuntimeConfig
	ReleasePluginCache func() error
}

func (b *gatewayRuntimeBundle) Close() {
	if b == nil {
		return
	}
	if b.Gateway != nil {
		closeIfSupported(b.Gateway)
	}
	b.Gateway = nil
	if b.IdleCompaction != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := b.IdleCompaction.drain(ctx)
		cancel()
		if err != nil {
			return
		}
	}
	if b.Engine != nil {
		b.Engine.DiscardIdleCompactionSources()
		closeIfSupported(b.Engine)
	}
	b.Engine = nil
	if b.Guardian != nil {
		_ = b.Guardian.Close()
		b.Guardian = nil
	}
	if b.Exec != nil {
		_ = b.Exec.Close()
		b.Exec = nil
	}
	if b.CloseCapabilities != nil {
		b.CloseCapabilities()
		b.CloseCapabilities = nil
	}
	if b.MCP != nil {
		_ = b.MCP.Close()
		b.MCP = nil
	}
	if b.ReleasePluginCache != nil {
		_ = b.ReleasePluginCache()
		b.ReleasePluginCache = nil
	}
}

func closeIfSupported(v any) {
	closer, ok := v.(interface{ Close() error })
	if !ok || closer == nil {
		return
	}
	_ = closer.Close()
}

func (s *runtimeComposition) loadGatewayBuildPlan(ctx context.Context, sandboxCfg SandboxConfig, runtimeCfg stackRuntimeConfig) (effectiveSessionConfig, error) {
	sandboxCfg = configstore.DefaultSandboxConfig(sandboxCfg)
	doc, err := s.loadGatewayAppConfig()
	if err != nil {
		return effectiveSessionConfig{}, err
	}
	posture := resolveProcessSecurityPosture(runtimeCfg)
	if posture.PolicyMode == policy.ProfileDangerFullAccess && !posture.FullAccessMode && s.revisions == nil {
		return effectiveSessionConfig{}, errors.New("gatewayapp: unrestricted Host access requires process authorization")
	}
	profile := sessionprofile.Profile{
		Execution:       "workspace-write",
		Workspace:       sessionprofile.Workspace{CWD: s.workspace.CWD},
		ExecutionConfig: sandbox.CloneExecutionConfig(s.executionConfig),
		Model:           runtimeDefaultModelAlias(runtimeCfg, s.lookup),
		ReasoningEffort: runtimeCfg.Model.ReasoningEffort,
		Permissions:     sessionprofile.Permissions{Mode: posture.PolicyMode, ApprovalMode: runtimeCfg.ApprovalMode},
		Inherit:         sessionprofile.Inheritance{CWDInstructions: true},
		ToolSets:        []sessionprofile.ToolSet{sessionprofile.ToolSetFS, sessionprofile.ToolSetShell, sessionprofile.ToolSetWeb, sessionprofile.ToolSetPlanning, sessionprofile.ToolSetCollaboration, sessionprofile.ToolSetComputerUse},
	}
	if r := s.revisions; r != nil {
		configuration, err := s.authorities.sessionProfiles.Configuration(ctx, r.binding.Scope, r.binding.SessionID)
		if err != nil {
			return effectiveSessionConfig{}, err
		}
		profile = configuration.Profile
		if err := sessionprofile.ValidateProfile(profile); err != nil {
			return effectiveSessionConfig{}, err
		}
		if !isACPModelProfile(profile.Model) {
			if _, err := r.resolveProfileModel(ctx, profile); err != nil {
				return effectiveSessionConfig{}, err
			}
		}
	}
	releasePluginCache := s.retainManagedPluginCaches(doc.Plugins)
	releaseOnError := true
	defer func() {
		if releaseOnError {
			_ = releasePluginCache()
		}
	}()
	var contribs plugin.Contributions
	var nativeConfiguration *sessionprofile.Configuration
	var mcpServers []mcp.ServerSpec
	if s.revisions == nil {
		contribs, nativeConfiguration, err = s.nativePluginContributions(doc.Plugins)
		if err != nil {
			return effectiveSessionConfig{}, err
		}
		mcpServers, err = resolveConfiguredMCPServers(doc.MCPServers, doc.WorkspaceTrust, s.workspace.CWD)
		if err != nil {
			return effectiveSessionConfig{}, err
		}
		isolatePluginMCPConflicts(mcpServers, &contribs, nil)
		runtimeCfg.Assembly, err = s.availablePluginAgentAssembly(runtimeCfg.BaseAssembly, &contribs, runtimeCfg)
		runtimeCfg.Plugins = clonePluginConfigs(doc.Plugins)
		runtimeCfg.PluginSkills = skill.ClonePluginBundles(contribs.SkillBundles)
	} else {
		// Revisable plugin contributions are sampled with MCP and Skills, below.
		runtimeCfg.Assembly.Agents, err = s.applicationChildren.agents(ctx)
	}
	if err != nil {
		return effectiveSessionConfig{}, err
	}
	releaseOnError = false
	return effectiveSessionConfig{
		Scope:               s.revisions,
		Profile:             profile,
		SandboxConfig:       sandboxCfg,
		RuntimeConfig:       runtimeCfg,
		Plugins:             contribs,
		NativeConfiguration: nativeConfiguration,
		MCPServers:          mcpServers,
		ReleasePluginCache:  releasePluginCache,
	}, nil
}

func (s *runtimeComposition) retainManagedPluginCaches(configs []PluginConfig) func() error {
	release := plugin.RetainManagedPluginCaches(s.authorities.storeDir, configs)
	var releaseOnce sync.Once
	return func() error {
		releaseOnce.Do(release)
		return s.pluginCacheLifecycleBackend().ReclaimManagedCaches(context.Background())
	}
}

func (s *runtimeComposition) loadGatewayAppConfig() (AppConfig, error) {
	if s != nil && s.activation != nil && s.activation.appConfig != nil {
		return configstore.Normalize(*s.activation.appConfig), nil
	}
	if s == nil || s.authorities.store == nil {
		return AppConfig{}, fmt.Errorf("gatewayapp: app config store unavailable")
	}
	return s.authorities.store.Load()
}

func (s *runtimeComposition) buildGatewayRuntime(
	ctx context.Context,
	plan effectiveSessionConfig,
) (*gatewayRuntimeBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtimeCfg := plan.RuntimeConfig
	s.reportPluginFailures(plan.Plugins)
	sandboxCfg := sandboxpolicy.EffectiveConfig(s.workspace.CWD, plan.SandboxConfig)
	bundle := &gatewayRuntimeBundle{ReleasePluginCache: plan.ReleasePluginCache}
	var bound *sessionprofile.Profile
	if plan.Scope != nil {
		bound = &plan.Profile
	}
	sandboxRuntime, sandboxPortConfig, err := newSessionSandbox(sandbox.Config{
		SkipAvailabilityProbe: s.passiveServeRoot,
		CWD:                   s.workspace.CWD,
		Execution:             sandbox.CloneExecutionConfig(s.executionConfig),
		BaseEnv:               runtimeCommandEnvironment(),
		HelperPath:            sandboxCfg.HelperPath,
		StateDir:              s.authorities.storeDir,
		HostAuthorityDir:      s.authorities.sandboxHostAuthorityDir,
		WritableRoots:         append([]string(nil), sandboxCfg.WritableRoots...),
		ReadOnlySubpaths:      append([]string(nil), sandboxCfg.ReadOnlySubpaths...),
	}, sandbox.Backend(sandboxCfg.RequestedType), bound)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	bundle.Exec = sandboxRuntime
	if sandboxRuntime != nil && !s.passiveServeRoot {
		logWindowsSandboxFallback(s.authorities.diagnostics, sandboxRuntime)
	}
	policyBase, effectivePolicyProfile, err := sessionPolicyRegistry(plan.Profile)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	sandboxCfg.WritableRoots = sandboxPortConfig.WritableRoots
	networkEnabled := configstore.SandboxNetworkEnabled(sandboxCfg)
	var sandboxPolicySnapshot sandbox.PolicySnapshot
	if sandboxRuntime != nil {
		sandboxPolicySnapshot = presets.EffectiveSandboxPolicy(
			effectivePolicyProfile,
			sandboxPortConfig,
			sandboxRuntime.Describe(),
			policy.ModeOptions{
				WorkspaceRoot:  s.workspace.CWD,
				TempRoot:       os.TempDir(),
				WritableRoots:  append([]string(nil), sandboxCfg.WritableRoots...),
				NetworkEnabled: &networkEnabled,
			},
		)
	}
	policyRegistry := toolpolicy.Registry{Base: policyBase, Authority: s.authorities.userID, Rules: s.policyRules}
	var source tool.Source
	if r := plan.Scope; r != nil {
		bundle.CloseCapabilities = r.closeCapabilities
		bundle.CapabilityStatus = r.capabilityStatus
		bundle.CapabilityRefresh = r.refreshMCPTools
		bundle.CapabilityUpdated = r.configurationCommitted
		policyRegistry.MCPSourceConsents = r.sourceConsents
		configuration, capabilities, err := r.currentCapabilities(ctx)
		if err != nil {
			bundle.Close()
			return nil, err
		}
		source = capabilities.source
		plan.Profile = configuration.Profile
	} else {
		mgr, err := s.configureSessionMCP(ctx, nil, plan.MCPServers, plan.Plugins.MCPServerSpecs, nil)
		if err != nil {
			bundle.Close()
			return nil, fmt.Errorf("gatewayapp: failed to initialize MCP servers: %w", err)
		}
		if mgr != nil {
			source = mgr
		}
		bundle.MCP = mgr
		bundle.CapabilityStatus = nativePluginStatus(plan.NativeConfiguration, plan.Plugins, mgr)
		bundle.CloseCapabilities = func() { s.detachMCP(mgr) }
	}
	resolveSkills := func(ctx context.Context) (skill.Catalog, error) {
		if err := ctx.Err(); err != nil {
			return skill.Catalog{}, err
		}
		catalog, _, err := s.sessionSkills(plan.Profile, runtimeCfg.PluginSkills...)
		return catalog, err
	}
	if plan.Scope != nil {
		resolveSkills = plan.Scope.liveSkillCatalog
	}
	catalog, err := resolveSkills(ctx)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	prompt, err := promptassembly.Build(promptassembly.Config{
		OmitUserInstructions: !plan.Profile.Inherit.CWDInstructions,
		AppName:              s.authorities.appName,
		WorkspaceDir:         s.workspace.CWD,
		BasePrompt:           runtimeCfg.SystemPrompt,
		SandboxPolicy:        sandboxPolicySnapshot,
		Catalog:              catalog,
	})
	if err != nil {
		bundle.Close()
		return nil, err
	}
	runtimeCfg.ResolvedPrompt = prompt.Prompt
	runtimeCfg.SkillCatalog = prompt.SkillCatalog
	metadata := map[string]any{"system_prompt": prompt.Prompt, "policy_network_enabled": networkEnabled}
	if pinned, ok := sandboxRuntime.(*applicationExecutionRuntime); ok {
		metadata[policy.MetadataExtraReadRoots] = pinned.access
	}
	if len(sandboxCfg.WritableRoots) > 0 {
		metadata[policy.MetadataWritableRoots] = sandboxCfg.WritableRoots
	}

	if err := ctx.Err(); err != nil {
		bundle.Close()
		return nil, err
	}
	assemble := func(profile sessionprofile.Profile, source tool.Source) (kernelimpl.RequestSelection, error) {
		tools, err := sessionTools(sandboxRuntime, profile, resolveSkills, plan.Scope)
		if err != nil {
			return kernelimpl.RequestSelection{}, err
		}
		return kernelimpl.RequestSelection{Tools: tools, Augment: s.sessionAugmenter(profile, source, resolveSkills, prompt.BasePrompt)}, nil
	}
	initial, err := assemble(plan.Profile, source)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	runtimeCfg.EstimatedPromptPrefixTokens = promptassembly.EstimateModelPromptPrefixTokens(prompt.Prompt, initial.Tools)
	compactionCfg := defaultCompactionConfig(runtimeCfg.ContextWindow)
	compactionCfg.Async.Enabled = runtimeCfg.Experimental[experimental.AsyncCompact]
	compactionCfg.Idle.Enabled = runtimeCfg.Experimental[experimental.IdleCompact]
	compactionCfg.EstimatedPromptPrefixTokens = runtimeCfg.EstimatedPromptPrefixTokens
	contextRouter, err := controlplane.NewContextRouter(s.sessions)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	localCfg := runtime.Config{
		Sessions:                 s.sessions,
		AgentFactory:             chat.Factory{},
		Hooks:                    hook.Set{ToolPolicy: policyRegistry, StreamMode: hook.StreamIncrementalRetry, ToolProjection: localResultProjection},
		DefaultPolicyMode:        effectivePolicyProfile,
		SandboxPolicy:            sandboxPolicySnapshot,
		DefaultApprovalMode:      string(kernelimpl.NormalizeApprovalMode(runtimeCfg.ApprovalMode)),
		PersistPolicyConsent:     s.persistPolicyConsent,
		Compaction:               compactionCfg,
		Diagnostics:              s.authorities.diagnostics,
		ControllerContextRouter:  contextRouter,
		ControllerEventForwarder: acpbridge.NewControllerForwarder(s.sessions),
		TaskStore:                s.authorities.taskStore,
		TaskOutput:               s.authorities.taskOutput,
		TaskActivityChanged:      s.runtimeTaskChanged,
		TaskCommitted:            s.taskCommitted,
		ChildApprovalRequester:   backgroundChildApprovalRequester{composition: s},
	}
	placement, prepare, endpoint := s.delegationPlacementResolver(runtimeCfg), s.prepareSpawnedACPSession, s.authorities.acpEndpointResolver
	if r := plan.Scope; r != nil {
		placement, prepare, endpoint = r.resolveACPEndpoint, r.prepareACPEndpoint, s.applicationChildren
	}
	var acpControlPlane *acpassembly.ControlPlane
	localCfg, acpControlPlane, err = injectACPControlPlane(
		localCfg,
		runtimeCfg.Assembly,
		placement, prepare, endpoint,
		s.retainRuntimeWork,
		s.controllerCollaboration,
	)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	bundle.ACPControlPlane = acpControlPlane
	fencedRuntime, sessionControl, err := s.buildSessionExecution(bundle, localCfg, contextRouter)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	resolverConfig := kernelimpl.AssemblyResolverConfig{
		Sessions:                      s.sessions,
		Assembly:                      runtimeCfg.Assembly,
		DefaultModelAlias:             runtimeDefaultModelAlias(runtimeCfg, s.lookup),
		ContextWindow:                 runtimeCfg.ContextWindow,
		ModelLookup:                   s.lookup,
		Tools:                         initial.Tools,
		BaseMetadata:                  metadata,
		ApprovalConfigurationSnapshot: s.captureTeamSnapshot,
		SessionApprovalModel:          guardianSessionModel,
		ApprovalJudgmentResolver: func(ctx context.Context, _ session.SessionRef) (judgment.Evaluator, error) {
			return s.boundJudgment(ctx, agentbinding.HandleGuardianScreen)
		},
		ApprovalModelResolver: s.sessionGuardianModel(runtimeCfg.ContextWindow, plan.Scope),
		ToolAugmenter:         initial.Augment,
	}
	if r := plan.Scope; r != nil {
		resolverConfig.AdmitTurn = r.admitTurn
		resolverConfig.ControllerAdmission = r.controllerAdmission
		resolverConfig.SelectRequest = func(ctx context.Context) (kernelimpl.RequestSelection, error) { return r.selectRequest(ctx, assemble) }
	}
	resolver, err := kernelimpl.NewAssemblyResolver(resolverConfig)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	guardianApprover := s.newGuardianApprover()
	bundle.Guardian = guardianApprover
	guardianApprover.queryNetwork = sandboxPolicySnapshot.Network
	gwConfig := kernelimpl.Config{
		Sessions:             s.sessions,
		Runtime:              fencedRuntime,
		TurnStartGate:        s.authorities.approvalRecovery,
		Control:              sessionControl,
		Resolver:             resolver,
		ExecutionValidator:   controlplane.ExecutionValidator{},
		DefaultApprovalMode:  kernelimpl.NormalizeApprovalMode(runtimeCfg.ApprovalMode),
		ApprovalApprover:     guardianApprover,
		SubmissionReferences: s.submissionReferenceProjector(),
		SessionStartHooks:    plan.Plugins.SessionStartHooks,
	}
	if r := plan.Scope; r != nil {
		gwConfig.ApprovalScope = r
		guardianApprover.queryTools = false
	}
	gw, err := kernelimpl.New(gwConfig)
	if err != nil {
		bundle.Close()
		return nil, err
	}
	bundle.Gateway = gw
	bundle.RuntimeConfig = runtimeCfg
	return bundle, nil
}

func runtimeDefaultModelAlias(runtimeCfg stackRuntimeConfig, lookup *modelLookup) string {
	if modelID := strings.TrimSpace(runtimeCfg.Model.ID); modelID != "" {
		return modelID
	}
	if lookup == nil {
		return ""
	}
	return lookup.DefaultID()
}

func (s *runtimeComposition) installGatewayRuntimeBundle(oldGateway *kernelimpl.Gateway, bundle *gatewayRuntimeBundle) error {
	if oldGateway != nil {
		bundle.Close()
		return errors.New("gatewayapp: refusing to replace an initialized Runtime")
	}
	// Initial construction keeps the default controller backend aligned with
	// the Runtime snapshot. Host mutations never enter this path.
	s.mu.RLock()
	oldControlPlane := s.acpControlPlane
	s.mu.RUnlock()
	if oldControlPlane != nil {
		if err := oldControlPlane.UpdateAgents(bundle.RuntimeConfig.Assembly.Agents); err != nil {
			bundle.Close()
			return err
		}
	}
	s.swapGatewayRuntime(bundle)
	return nil
}

func (s *runtimeComposition) swapGatewayRuntime(bundle *gatewayRuntimeBundle) {
	s.workspaceCloseMu.Lock()
	defer s.workspaceCloseMu.Unlock()

	s.mu.Lock()
	oldExec := s.exec
	oldGuardian := s.guardian
	oldMcpMgr := s.mcpMgr
	oldCapabilityClose := s.capabilityClose
	oldPluginCacheRelease := s.pluginCacheRelease
	s.activeRuntime = cloneActiveRuntimeConfig(bundle.RuntimeConfig)
	s.gateway = bundle.Gateway
	s.exec = bundle.Exec
	s.engine = bundle.Engine
	s.idleCompaction = bundle.IdleCompaction
	s.guardian = bundle.Guardian
	bundle.Guardian = nil
	s.placement = bundle.Placement
	s.acpControlPlane = bundle.ACPControlPlane
	s.mcpMgr = bundle.MCP
	s.capabilityClose = bundle.CloseCapabilities
	s.capabilityStatus = bundle.CapabilityStatus
	s.capabilityRefresh = bundle.CapabilityRefresh
	s.capabilityUpdated = bundle.CapabilityUpdated
	bundle.CloseCapabilities = nil
	bundle.CapabilityStatus = nil
	bundle.CapabilityRefresh = nil
	bundle.CapabilityUpdated = nil
	s.pluginCacheRelease = bundle.ReleasePluginCache
	bundle.ReleasePluginCache = nil
	s.mu.Unlock()
	if oldGuardian != nil {
		_ = oldGuardian.Close()
	}
	if oldExec != nil {
		_ = oldExec.Close()
	}
	if oldCapabilityClose != nil {
		oldCapabilityClose()
	}
	if oldMcpMgr != nil {
		_ = oldMcpMgr.Close()
	}
	if oldPluginCacheRelease != nil {
		_ = oldPluginCacheRelease()
	}
}

func stackSkillDiscoveryDirs(workspaceDir string, configured []string) []string {
	if configured != nil {
		return cloneStringSlicePreserveNil(configured)
	}
	return skilldiscovery.DefaultDiscoveryDirs(workspaceDir)
}

// resolveGatewayPluginContributions samples persisted package availability.
// Package failures remain attached to their own sources for diagnostics.
func resolveGatewayPluginContributions(productDefaults plugin.BuiltinPackage, configs []PluginConfig, storeDir, workspaceDir string) (plugin.Contributions, error) {
	selected := plugin.OptionalUserConfigs(configs)
	paths := plugin.RuntimePaths{StoreDir: storeDir, WorkspaceDir: workspaceDir}
	contributions, err := plugin.ResolveAvailableContributions(selected, paths)
	if err == nil {
		contributions = productDefaults.Available(contributions, paths, configs...)
	}
	if err != nil {
		return plugin.Contributions{}, fmt.Errorf("gatewayapp: %w", err)
	}
	return contributions, nil
}

// sessionAugmenter is the only place that adds participant tools, MCP prefix
// tools and live Skill instructions to a model request.
func (s *runtimeComposition) sessionAugmenter(profile sessionprofile.Profile, source tool.Source, skills func(context.Context) (skill.Catalog, error), prompt string) kernelimpl.ToolAugmenter {
	return func(ctx context.Context, req kernelimpl.ToolAugmentContext) (kernelimpl.ToolAugmentation, error) {
		out := kernelimpl.ToolAugmentation{DeferredTools: source, Metadata: map[string]any{}, ResolveSessionInstructions: sessionSkillInstructions(s.sessions, req.SessionRef, skills)}
		var guidance string
		if profile.HasToolSet(sessionprofile.ToolSetCollaboration) {
			active, err := s.sessions.Session(ctx, req.SessionRef)
			if err != nil {
				return out, err
			}
			identity := s.spawnedCollaboratorIdentity(ctx, active)
			out.Tools = s.collaborationTools(active, identity)
			if s.applicationChildren != nil {
				out.Tools = s.applicationChildren.leaseTools(out.Tools)
			}
			if !sessionvisibility.IsSpawnedSubagentSession(active) {
				start, err := s.sessionSpawnTool(ctx, req.Session)
				if err != nil {
					return out, err
				}
				out.Tools = append([]tool.Tool{start}, out.Tools...)
			}
			guidance = collaborationInstructions(active, identity, out.Tools)
		}
		hints, err := codeModeHintsForSession(ctx, s.sessions, req.SessionRef, source)
		if err != nil {
			return out, err
		}
		out.Metadata[codemode.MetadataSelectedTools] = hints
		out.Metadata["system_prompt"] = promptassembly.WithCollaborationGuidance(prompt, guidance)
		if prefix, ok := source.(interface{ PrefixTools() []tool.Tool }); ok {
			out.Tools = append(out.Tools, prefix.PrefixTools()...)
		}
		return out, nil
	}
}
