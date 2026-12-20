package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/policy/presets"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/kernel"
)

type scopedTool struct {
	tool.Tool
	store *sessionprofile.Store
	scope sessionprofile.Scope
}

func (t scopedTool) Call(ctx context.Context, call tool.Call) (tool.Result, error) {
	if err := t.store.CheckActive(ctx, t.scope); err != nil {
		return tool.Result{}, err
	}
	return t.Tool.Call(ctx, call)
}

type sessionRevisions struct {
	composition *runtimeComposition
	binding     sessionprofile.Binding
	// Each request pins the current Host provider catalog, not the catalog
	// detached when this Session's native executor was activated.
	modelLookup        func(context.Context) (*modelLookup, error)
	capabilitiesMu     sync.Mutex
	capabilities       *sessionCapabilities
	mcpManager         *mcp.Manager
	mcpSelection       uint64
	declaredMCP        []mcp.ServerSpec
	mcpConsents        map[string][]sessionprofile.MCPSourceConsent
	desiredRevision    uint64
	failedMCPRevision  uint64
	capabilitiesClosed bool
}

func (r *sessionRevisions) admitTurn(ctx context.Context, intent kernel.TurnIntent) error {
	if intent.SessionRef.SessionID != r.binding.SessionID {
		return appserver.ErrUnauthorized
	}
	if strings.TrimSpace(intent.ModelHint) != "" || strings.TrimSpace(intent.ModeName) != "" {
		return fmt.Errorf("gatewayapp: use configuration updates for model changes; permissions are creation-bound")
	}
	source, ok := ctx.Value(applicationSourceContextKey{}).(sessionprofile.Source)
	if !ok || sessionprofile.ValidateSource(source) != nil {
		return fmt.Errorf("gatewayapp: missing trusted source admission")
	}
	return nil
}

// selectRequest reads a coherent revision. The kernel builds both the initial
// AgentSpec and every subsequent unsent request from the same selection.
func (r *sessionRevisions) selectRequest(ctx context.Context, assemble func(sessionprofile.Profile, tool.Source) (kernel.RequestSelection, error)) (kernel.RequestSelection, error) {
	store := r.composition.authorities.sessionProfiles
	configuration, capabilities, err := r.currentCapabilities(ctx)
	if err != nil {
		return kernel.RequestSelection{}, err
	}
	resolved, err := r.resolveProfileModel(ctx, configuration.Profile)
	if err != nil {
		return kernel.RequestSelection{}, err
	}
	resolved.FastMode = configuration.Profile.ServiceTier == "priority"
	selection, err := assemble(configuration.Profile, capabilities.source)
	if err != nil {
		return kernel.RequestSelection{}, err
	}
	selection.Model = resolved
	selection.Snapshot = agent.ModelRequestSnapshot{Revision: strconv.FormatUint(configuration.Revision, 10),
		Validate: func(ctx context.Context) (func(), error) {
			unlock, err := store.GuardConfiguration(ctx, r.binding.Scope, r.binding.SessionID, configuration.Revision)
			if errors.Is(err, sessionprofile.ErrConfigurationStale) {
				return nil, agent.ErrModelRequestSnapshotStale
			}
			return unlock, err
		},
		Admit: func(ctx context.Context, request agent.ModelRequestAdmission) error {
			err := store.AdmitRequest(ctx, r.binding.Scope, r.binding.SessionID, sessionprofile.RequestConfiguration{
				Revision: configuration.Revision, RequestID: request.RequestID, TurnID: request.TurnID, JobID: request.JobID,
				Model: resolved.Model.Name(), ReasoningEffort: resolved.ReasoningEffort,
				ServiceTier: configuration.Profile.ServiceTier, ToolsVersion: configuration.Profile.ToolsVersion,
			})
			if errors.Is(err, sessionprofile.ErrConfigurationStale) {
				return agent.ErrModelRequestSnapshotStale
			}
			return err
		},
	}
	return selection, nil
}

func sessionPolicyRegistry(profile sessionprofile.Profile) (policy.Registry, string, error) {
	mode := sessionPolicyMode(profile)
	if mode != toolsOnlyPolicyProfile {
		registry, err := presets.NewRegistry()
		if err == nil && mode == policy.ProfileDangerFullAccess {
			err = registry.Register(presets.DangerFullAccessMode())
		}
		return registry, mode, err
	}
	registry, err := policy.NewMemory(policy.NamedMode{ID: mode, Decide: func(ctx context.Context, input policy.ToolContext) (policy.Decision, error) {
		if input.Tool.Name == codemode.ToolName && codemode.IsDefinition(input.Tool) {
			var source struct {
				File string `json:"file"`
			}
			_ = json.Unmarshal(input.Call.Input, &source)
			if source.File == "" {
				return policy.Decision{Action: policy.ActionAllow}, nil
			}
			return policy.Decision{Action: policy.ActionDeny, Reason: "file source requires the original filesystem read authority"}, nil
		}
		if input.Tool.Name == tasktool.ToolName {
			var control struct {
				Action string `json:"action"`
			}
			_ = json.Unmarshal(input.Call.Input, &control)
			if control.Action == "write" {
				return policy.Decision{Action: policy.ActionDeny, Reason: "tools-only execution does not grant native command input"}, nil
			}
			return policy.Decision{Action: policy.ActionAllow}, nil
		}
		if mcp.IsDefinition(input.Tool) || mcp.IsSearchDefinition(input.Tool) || input.Tool.Name == "Skill" {
			return policy.Decision{Action: policy.ActionAllow}, nil
		}
		switch input.Tool.Name {
		case "StartThread", "ReadMessages", "ListThreads", "SendMessage", "ReadThread", "WaitThread":
			return policy.Decision{Action: policy.ActionAllow}, nil
		}
		switch input.Tool.Name {
		case names.WebFetch, names.WebSearch, names.Plan:
			return policy.Decision{Action: policy.ActionAllow}, nil
		}
		return policy.Decision{Action: policy.ActionDeny, Reason: "tool is unavailable in tools-only execution"}, nil
	}})
	return registry, mode, err
}
