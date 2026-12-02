package gatewayapp

import (
	"context"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func (r *applicationTurnResolver) selectProfileController(ctx context.Context, active session.Session) (session.Session, error) {
	configuration, err := r.composition.authorities.sessionProfiles.Configuration(ctx, r.binding.Scope, active.SessionID)
	if err != nil {
		return active, err
	}
	req := kernel.HandoffControllerRequest{
		SessionRef: active.SessionRef, ExpectedRevision: &active.Revision, ExpectedControllerEpoch: active.Controller.EpochID,
		Kind: session.ControllerKindKernel, Source: "session_profile", Reason: "Session profile model selection changed",
	}
	if isACPModelProfile(configuration.Profile.Model) {
		frozen, err := r.composition.resolveProfileACPController(ctx, configuration.Profile)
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
	frozen, err := r.composition.resolveProfileACPController(ctx, configuration.Profile)
	if err != nil {
		return kernel.ResolvedTurn{}, err
	}
	if active.Controller.Placement.Fingerprint != frozen.Fingerprint {
		return kernel.ResolvedTurn{}, sessionprofile.ErrConfigurationStale
	}
	store := r.composition.authorities.sessionProfiles
	return kernel.ResolvedTurn{RunRequest: agent.RunRequest{
		SessionRef: req.SessionRef, InputKind: req.InputKind, Input: req.Input, DisplayInput: req.DisplayInput,
		ContentParts: req.ContentParts, InputActor: req.InputActor, Inputs: req.Inputs,
		ControllerPrompt: &agent.ControllerPromptAdmission{
			Guard: func(ctx context.Context) (func(), error) {
				return store.GuardConfiguration(ctx, r.binding.Scope, r.binding.SessionID, configuration.Revision)
			},
			Accepted: func(ctx context.Context, turnID string) error {
				profile := configuration.Profile
				return store.RecordControllerPrompt(ctx, r.binding.Scope, r.binding.SessionID, sessionprofile.RequestConfiguration{
					Revision: configuration.Revision, RequestID: turnID, TurnID: turnID,
					Model: frozen.Model, ReasoningEffort: frozen.ReasoningEffort,
					ServiceTier: profile.ServiceTier, ToolsVersion: profile.ToolsVersion,
				})
			},
		},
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
	if !cfg.BuiltinRuntime {
		return agents.NormalizeSessionOptions(cfg.SessionOptions), nil
	}
	return r.composition.applicationChildren.prepare(ctx, id, cfg)
}
