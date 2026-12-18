package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	acp "github.com/caelis-labs/acp-go-sdk"
	sdkplacement "github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/spawn"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/placement"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
	"github.com/google/uuid"
)

func (s *runtimeComposition) controllerCollaboration(ctx context.Context, ref session.SessionRef, binding session.ControllerBinding, cfg subagent.AgentConfig) (subagent.AgentConfig, error) {
	if cfg.BuiltinRuntime {
		return cfg, nil
	}
	cfg.MCPServers, cfg.MCPGrant, cfg.SessionSetupCurrent = nil, nil, nil
	if store := s.authorities.sessionProfiles; store != nil {
		owner, err := store.BindingForSession(ctx, ref.SessionID)
		switch {
		case errors.Is(err, sessionprofile.ErrNotFound):
			// Ordinary Sessions use the existing collaboration policy.
		case err != nil:
			return cfg, err
		case owner.Child != nil:
			return cfg, nil
		default:
			current, err := store.Configuration(ctx, owner.Scope, ref.SessionID)
			if err != nil {
				return cfg, err
			}
			collaborationEnabled := current.Profile.HasToolSet(sessionprofile.ToolSetCollaboration)
			if cfg.HostedAdapterID != "" && (len(current.Profile.MCPServers) != 0 || collaborationEnabled) {
				return cfg, errors.New("Session MCP declarations and Thread collaboration require a local external ACP launcher")
			}
			active, err := s.sessions.Session(ctx, ref)
			if err != nil {
				return cfg, err
			}
			cfg.MCPServers, err = sessionACPDeclarations(current.Profile.MCPServers, active.CWD)
			if err != nil {
				return cfg, err
			}
			for _, declaration := range cfg.MCPServers {
				if declaration.Stdio != nil && cfg.WorkDir != "" {
					launcherDir, err := workspaceidentity.CanonicalDirectory(cfg.WorkDir)
					if err != nil || launcherDir != active.CWD {
						return cfg, errors.New("ACP launcher working directory conflicts with the Session stdio MCP working directory")
					}
				}
			}
			cfg.SessionSetupCurrent = func(ctx context.Context) (bool, error) {
				next, err := store.Configuration(ctx, owner.Scope, ref.SessionID)
				return next.Revision == current.Revision, err
			}
			if !collaborationEnabled {
				return cfg, nil
			}
		}
	}
	service := s.authorities.collaboration
	process := s.runtimeProcessSnapshot()
	if service == nil || process.childControlURL == "" {
		if cfg.SessionSetupCurrent != nil {
			return cfg, errors.New("external ACP collaboration requires a managed Host endpoint")
		}
		// Ordinary embedded clients can operate without collaboration.
		return cfg, nil
	}
	command, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	spawnTool, err := s.controllerSpawnTool(ctx, binding.Placement)
	if err != nil {
		return cfg, err
	}
	definitions, err := json.Marshal(append(collaboration.Definitions(true), spawnTool.Definition()))
	if err != nil {
		return cfg, err
	}
	grant := service.Prepare(collaboration.Identity{Session: ref.SessionID, Member: "parent"}, binding.EpochID)
	cfg.MCPGrant = grant
	cfg.MCPServers = append(cfg.MCPServers, acp.McpServer{Stdio: &acp.McpServerStdio{Name: collaboration.MCPServerName, Command: command, Args: []string{"collaboration", "mcp", "--stdio"}, Env: []acp.EnvVariable{
		{Name: "CAELIS_COLLABORATION_URL", Value: process.childControlURL}, {Name: "CAELIS_COLLABORATION_TOKEN", Value: grant.Token()}, {Name: "CAELIS_COLLABORATION_TOOLS", Value: string(definitions)},
	}}})
	return cfg, nil
}

// AuthorizeController fences retained ACP credentials against the live Session policy.
func (b *collaborationBackend) AuthorizeController(ctx context.Context, identity collaboration.Identity) error {
	store := b.profiles
	if store == nil {
		return nil
	}
	owner, err := store.BindingForSession(ctx, identity.Session)
	if errors.Is(err, sessionprofile.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := store.Configuration(ctx, owner.Scope, identity.Session)
	if err != nil {
		return err
	}
	if owner.Child != nil || !current.Profile.HasToolSet(sessionprofile.ToolSetCollaboration) {
		return errors.New("Session collaboration is disabled")
	}
	return nil
}

func (b *collaborationBackend) Start(ctx context.Context, identity collaboration.Identity, expected string, args json.RawMessage) (json.RawMessage, error) {
	b.router.mu.RLock()
	registry := b.router.runtimes
	b.router.mu.RUnlock()
	if registry == nil {
		return nil, errors.New("collaboration runtime unavailable")
	}
	rt, active, release, err := registry.acquireControlRuntime(ctx, identity.Session, runtimeUseActivation)
	if err != nil {
		return nil, err
	}
	if release != nil {
		defer func() { _ = release(context.WithoutCancel(ctx)) }()
	}
	if identity.Member != "parent" || active.Controller.Kind != session.ControllerKindACP || active.Controller.EpochID != expected || rt == nil || rt.instance == nil {
		return nil, errors.New("controller identity changed")
	}
	spawnTool, err := rt.instance.controllerSpawnTool(ctx, active.Controller.Placement)
	if err != nil {
		return nil, err
	}
	call := tool.Call{ID: "collaboration-" + uuid.NewString(), Name: spawn.ToolName, Input: args}
	result, err := rt.instance.engine.CallControllerSpawn(ctx, active.SessionRef, expected, spawnTool, call)
	if err != nil {
		if tool.HasFailedReply(err) {
			return nil, errors.New("StartThread was rejected by the current execution policy")
		}
		return nil, err
	}
	if value, ok := result.Structured(); ok {
		return value, nil
	}
	return nil, errors.New("StartThread returned no structured result")
}

// Discovery and execution use the same activation-scoped delegation catalog.
func (s *runtimeComposition) controllerSpawnTool(ctx context.Context, frozen sdkplacement.Placement) (spawn.Tool, error) {
	if s.applicationChildren != nil {
		return s.sessionSpawnTool(ctx, placement.SessionContext{})
	}
	selected := placement.SessionContext{ProfileID: frozen.ProfileID, Effort: frozen.ReasoningEffort}
	snapshot, err := s.placementSnapshot(ctx)
	if err != nil {
		return spawn.Tool{}, err
	}
	if profile, ok := modelprofile.Lookup(snapshot.placement.Profiles, selected.ProfileID); ok {
		selected.Speed = profile.SelectedSpeed(frozen)
	}
	return s.sessionSpawnTool(ctx, selected)
}

func (s *runtimeComposition) sessionSpawnTool(ctx context.Context, selected placement.SessionContext) (spawn.Tool, error) {
	var agents []task.DelegationAgent
	var targets map[string]task.Target
	var err error
	scope := s.applicationChildren
	if scope != nil {
		agents, targets, err = scope.spawnTargets(ctx)
	} else {
		agents, targets, err = s.delegationSpawnConfiguration(selected)
	}
	if err != nil {
		return spawn.Tool{}, err
	}
	start := spawn.NewWithTargets(agents, targets)
	if scope != nil {
		start = start.WithAdmission(func(ctx context.Context) error { _, err := scope.source(ctx); return err })
	}
	return start, nil
}
