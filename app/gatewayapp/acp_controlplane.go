package gatewayapp

import (
	"context"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/agentbinding"
	acpassembly "github.com/caelis-labs/caelis/internal/acpagentbridge/assembly"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/controller"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/endpoint"
	acpsubagent "github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

// LoadHistory resolves the current external ACP control plane only when one
// selected child overlay asks for provider-owned Session history.
func (s *runtimeComposition) LoadHistory(ctx context.Context, req task.HistoryRequest) (session.LoadedSession, error) {
	if s == nil {
		return session.LoadedSession{}, fmt.Errorf("gatewayapp: stack is unavailable")
	}
	s.mu.RLock()
	controlPlane := s.acpControlPlane
	s.mu.RUnlock()
	if controlPlane == nil || controlPlane.Subagents == nil {
		return session.LoadedSession{}, fmt.Errorf("gatewayapp: ACP subagent history loader is unavailable")
	}
	return controlPlane.Subagents.LoadHistory(ctx, req)
}

func (s *runtimeComposition) currentACPManager() *controller.Manager {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.acpControlPlane == nil {
		return nil
	}
	return s.acpControlPlane.Controllers
}

func (s *runtimeComposition) delegationPlacementResolver(runtimeCfg stackRuntimeConfig) acpsubagent.PlacementResolver {
	return func(ctx context.Context, spawn task.SpawnContext, req task.TargetRequest) (acpsubagent.AgentConfig, error) {
		cfg, err := s.resolveDelegationPlacement(ctx, req, runtimeCfg)
		if err == nil && cfg.BuiltinRuntime && !runtimeCfg.DangerouslySkipPermissions && spawn.ApprovalMode != "" {
			// Spawn carries the effective Session mode, which may have changed
			// since this Runtime's assembly was built.
			cfg.SessionOptions = spawnedCaelisSessionOptions(cfg.SessionOptions, spawn.ApprovalMode)
		}
		if err == nil && !cfg.BuiltinRuntime && spawn.TaskID != "" && cfg.SystemSceneID != string(agentbinding.HandleReviewer) {
			servers, grant, installErr := s.collaborationServers(spawn)
			if installErr != nil {
				return cfg, installErr
			}
			if grant != nil {
				cfg.MCPServers, cfg.MCPGrant = servers, grant
			}
		}
		return cfg, err
	}
}

func injectACPControlPlane(
	cfg runtime.Config,
	resolved assembly.ResolvedAssembly,
	placementResolver acpsubagent.PlacementResolver,
	sessionPreparer acpsubagent.SessionPreparer,
	endpointResolver endpoint.Resolver,
	retainWork func(session.SessionRef) func(),
	controllerMCP ...controller.CollaborationResolver,
) (runtime.Config, *acpassembly.ControlPlane, error) {
	var collaborationResolver controller.CollaborationResolver
	if len(controllerMCP) > 0 {
		collaborationResolver = controllerMCP[0]
	}
	controlPlane, err := acpassembly.NewControlPlane(acpassembly.ControlPlaneConfig{
		Diagnostics:             cfg.Diagnostics,
		ControllerCollaboration: collaborationResolver,
		RetainChildExecution:    retainWork,
		Agents:                  resolved.Agents,
		PlacementResolver:       placementResolver,
		SessionPreparer:         sessionPreparer,
		EndpointResolver:        endpointResolver,
	})
	if err != nil {
		return cfg, nil, err
	}
	cfg.Controllers = controlPlane.Controllers
	cfg.Subagents = controlPlane.Subagents
	return cfg, controlPlane, nil
}
