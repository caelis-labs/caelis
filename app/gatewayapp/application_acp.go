package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	acp "github.com/caelis-labs/acp-go-sdk"
	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/control/modelprofile"
	controlplacement "github.com/caelis-labs/caelis/control/placement"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/kernel"
	"github.com/google/uuid"
)

func applicationACPModel(selector string) bool {
	return strings.HasPrefix(modelprofile.NormalizeID(selector), "acp:")
}

// The desired profile is the model authority. The Session controller records
// only the placement and endpoint used by the standard ACP execution path.
func (s *runtimeComposition) applicationACPPlacement(ctx context.Context, profile sessionprofile.Profile) (placement.Placement, error) {
	snapshot, err := s.placementSnapshot(ctx)
	if err != nil {
		return placement.Placement{}, err
	}
	selected, ok := modelprofile.Lookup(snapshot.placement.Profiles, profile.Model)
	if !ok || selected.Kind() != modelprofile.BackendACP {
		return placement.Placement{}, errorcode.New(errorcode.InvalidArgument, "application ACP model is not configured on this Host")
	}
	frozen, err := controlplacement.ResolveProfile(snapshot.placement, selected.ID, profile.ReasoningEffort)
	if err != nil {
		return placement.Placement{}, errorcode.Wrap(errorcode.InvalidArgument, "resolve application ACP model", err)
	}
	if profile.ServiceTier != "" {
		if profile.ServiceTier != "priority" {
			return placement.Placement{}, errorcode.New(errorcode.Unsupported, "application ACP service tier is unsupported")
		}
		frozen, err = selected.ApplySpeed(frozen, "fast")
		if err != nil {
			return placement.Placement{}, errorcode.Wrap(errorcode.Unsupported, "resolve application ACP service tier", err)
		}
	}
	return frozen, nil
}

func (r *applicationTurnResolver) prepareApplicationController(ctx context.Context, active session.Session) (session.Session, error) {
	configuration, err := r.composition.authorities.sessionProfiles.Configuration(ctx, r.binding.Scope, active.SessionID)
	if err != nil {
		return active, err
	}
	req := kernel.HandoffControllerRequest{
		SessionRef: active.SessionRef, ExpectedRevision: &active.Revision, ExpectedControllerEpoch: active.Controller.EpochID,
		Kind: session.ControllerKindKernel, Source: "application_profile", Reason: "application model selection changed",
	}
	if applicationACPModel(configuration.Profile.Model) {
		frozen, err := r.composition.applicationACPPlacement(ctx, configuration.Profile)
		if err != nil {
			return active, err
		}
		if active.Controller.Kind == session.ControllerKindACP && active.Controller.Placement.Fingerprint == frozen.Fingerprint {
			return active, nil
		}
		req.Kind, req.Agent, req.Placement = session.ControllerKindACP, frozen.Agent, frozen
	} else if active.Controller.Kind != session.ControllerKindACP {
		return active, nil
	}
	return r.composition.currentGateway().HandoffController(ctx, req)
}

func (r *applicationTurnResolver) ResolveControllerTurn(ctx context.Context, req kernel.BeginTurnRequest) (kernel.ResolvedTurn, error) {
	if req.SessionRef.SessionID != r.binding.SessionID {
		return kernel.ResolvedTurn{}, appserver.ErrUnauthorized
	}
	if _, err := r.composition.applicationChildren.source(ctx); err != nil {
		return kernel.ResolvedTurn{}, err
	}
	configuration, err := r.composition.authorities.sessionProfiles.Configuration(ctx, r.binding.Scope, r.binding.SessionID)
	if err != nil {
		return kernel.ResolvedTurn{}, err
	}
	active, err := r.composition.sessions.Session(ctx, req.SessionRef)
	if err != nil {
		return kernel.ResolvedTurn{}, err
	}
	frozen, err := r.composition.applicationACPPlacement(ctx, configuration.Profile)
	if err != nil {
		return kernel.ResolvedTurn{}, err
	}
	if active.Controller.Placement.Fingerprint != frozen.Fingerprint {
		return kernel.ResolvedTurn{}, sessionprofile.ErrConfigurationStale
	}
	return kernel.ResolvedTurn{RunRequest: agent.RunRequest{
		SessionRef: req.SessionRef, InputKind: req.InputKind, Input: req.Input, DisplayInput: req.DisplayInput,
		ContentParts: req.ContentParts, InputActor: req.InputActor, Inputs: req.Inputs,
	}}, nil
}

func (r *applicationTurnResolver) resolveACPEndpoint(ctx context.Context, parent task.SpawnContext, req task.TargetRequest) (assembly.AgentConfig, error) {
	children := r.composition.applicationChildren
	if req.Target.Placement.Kind != placement.KindAgent || parent.TaskID != "" {
		return children.resolve(ctx, parent, req)
	}
	if parent.SessionRef.SessionID != r.binding.SessionID || r.binding.Child != nil {
		return assembly.AgentConfig{}, appserver.ErrUnauthorized
	}
	return r.composition.resolveDelegationPlacement(ctx, req, r.composition.activeRuntime)
}

// Only the hosted native child route reads a locally owned child binding.
func (r *applicationTurnResolver) prepareACPEndpoint(ctx context.Context, id string, cfg assembly.AgentConfig) (agents.SessionOptions, error) {
	if _, ok := cfg.MCPGrant.(applicationACPGrant); ok {
		return agents.NormalizeSessionOptions(cfg.SessionOptions), nil
	}
	return r.composition.applicationChildren.prepare(ctx, id, cfg)
}

type applicationACPGrant struct {
	*collaboration.Grant
	resolver     *applicationTurnResolver
	revision     uint64
	instructions string
}

func (g applicationACPGrant) Valid() bool {
	g.resolver.capabilitiesMu.Lock()
	defer g.resolver.capabilitiesMu.Unlock()
	return !g.resolver.capabilitiesClosed && g.revision == g.resolver.desiredRevision && g.Grant.Valid()
}

func (g applicationACPGrant) PreparePrompt(ctx context.Context) (string, error) {
	r := g.resolver
	if _, err := r.composition.applicationChildren.source(ctx); err != nil {
		return "", err
	}
	release, err := r.composition.authorities.sessionProfiles.GuardConfiguration(ctx, r.binding.Scope, r.binding.SessionID, g.revision)
	if err != nil {
		return "", err
	}
	defer release()
	return "<caelis-application-instructions>\n" + g.instructions + "\nUse the caelis_application MCP server for Application tools and the Skill tool for configured Skills.\n</caelis-application-instructions>", nil
}

// Application instructions accompany each prompt, so there is no setup
// receipt to remove when the transport proves the prompt did not start.
func (applicationACPGrant) ForgetPrompt(context.Context) error { return nil }

func (r *applicationTurnResolver) configureACPTools(ctx context.Context, ref session.SessionRef, binding session.ControllerBinding, cfg assembly.AgentConfig) (assembly.AgentConfig, error) {
	configuration, capabilities, err := r.currentCapabilities(ctx)
	if err != nil {
		return cfg, err
	}
	frozen, err := r.composition.applicationACPPlacement(ctx, configuration.Profile)
	if err != nil {
		return cfg, err
	}
	if frozen.Fingerprint != binding.Placement.Fingerprint {
		return cfg, sessionprofile.ErrConfigurationStale
	}
	service := r.composition.authorities.collaboration
	endpoint := r.composition.runtimeProcessSnapshot().childControlURL
	if service == nil || endpoint == "" {
		return cfg, errorcode.New(errorcode.Unsupported, "application ACP requires a managed Host tool bridge")
	}
	command, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	available, _, err := r.tools(ctx, configuration.Profile, capabilities)
	if err != nil {
		return cfg, err
	}
	if source, ok := capabilities.source.(applicationMCPSource); ok && source.manager != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		select {
		case <-source.manager.Initialized():
		case <-waitCtx.Done():
			return cfg, waitCtx.Err()
		}
		available = append(available, source.Tools()...)
	}
	tools := make(map[string]tool.Tool, len(available))
	definitions := make([]tool.Definition, 0, len(available))
	for _, item := range available {
		definition := item.Definition()
		if tools[definition.Name] == nil {
			tools[definition.Name] = item
			definitions = append(definitions, definition)
		}
	}
	body, err := json.Marshal(definitions)
	if err != nil {
		return cfg, err
	}
	grant := service.PrepareControllerTools(collaboration.Identity{Session: ref.SessionID, Member: "parent"}, binding.EpochID, func(callCtx context.Context, req collaboration.Request) (json.RawMessage, error) {
		selected := tools[req.Tool]
		if selected == nil {
			return nil, errors.New("tool is unavailable to this Application Session")
		}
		call := tool.Call{ID: "application-" + uuid.NewString(), Name: req.Tool, Input: req.Arguments}
		result, err := r.composition.engine.CallControllerTool(callCtx, ref, binding.EpochID, selected, call)
		if err != nil {
			return nil, err
		}
		if value, ok := result.Structured(); ok {
			return value, nil
		}
		return json.Marshal(tool.ModelParts(result.Content))
	})
	cfg.MCPGrant = applicationACPGrant{Grant: grant, resolver: r, revision: configuration.Revision, instructions: configuration.Profile.Instructions}
	cfg.MCPServers = []acp.McpServer{{Stdio: &acp.McpServerStdio{
		Name: "caelis_application", Command: command, Args: []string{"collaboration", "mcp", "--stdio"}, Env: []acp.EnvVariable{
			{Name: "CAELIS_COLLABORATION_URL", Value: endpoint},
			{Name: "CAELIS_COLLABORATION_TOKEN", Value: grant.Token()},
			{Name: "CAELIS_COLLABORATION_TOOLS", Value: string(body)},
		},
	}}}
	return cfg, nil
}
