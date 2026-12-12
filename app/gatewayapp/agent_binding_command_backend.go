package gatewayapp

import (
	"context"
	"errors"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/agentbinding"
	appserver "github.com/caelis-labs/caelis/control/appserver"
)

func (s *controlCommandBackend) executeAgentBindingCommand(ctx context.Context, action appserver.Action, request any) (appserver.CommandResult, error) {
	result, err := s.mutateAgentBindingsAtRevision(ctx, action, request)
	commandResult := configurationCommandResult(result.Revision)
	if result.Warning != nil {
		commandResult.Detail = "Agent binding configuration committed; " + result.Warning.Error()
	}
	return commandResult, classifyAgentBindingMutationError(err)
}

func (s *controlCommandBackend) mutateAgentBindingsAtRevision(ctx context.Context, action appserver.Action, request any) (configurationMutation, error) {
	result := configurationMutation{}
	expected, update, err := agentBindingMutation(action, request)
	if err != nil {
		return result, err
	}
	if s == nil || s.composition.authorities.store == nil {
		return result, errors.New("gatewayapp: Agent binding configuration is unavailable")
	}
	doc, err := s.composition.authorities.store.LoadForUpdate(ctx, &expected)
	result.Revision = doc.ConfigurationRevision
	if err != nil {
		return result, err
	}
	next, err := update(doc)
	if errors.Is(err, agentbinding.ErrRetiredHandle) {
		return result, errorcode.Wrap(errorcode.InvalidArgument, err.Error(), err)
	}
	if err != nil {
		return result, errorcode.Wrap(errorcode.InvalidArgument, "gatewayapp: invalid Agent binding mutation", err)
	}
	doc.AgentBindings = next
	if err := s.composition.validateAgentAssemblyCandidate(doc); err != nil {
		return result, errorcode.Wrap(errorcode.InvalidArgument, "gatewayapp: invalid Agent binding assembly", err)
	}
	doc.AgentBindings = agentbinding.NormalizeConfiguration(next)

	return s.commitConfiguration(ctx, doc, "Agent binding")
}

func agentBindingMutation(
	action appserver.Action,
	request any,
) (expected uint64, update func(AppConfig) (agentbinding.Configuration, error), err error) {
	switch req := request.(type) {
	case appserver.BindAgentBindingRequest:
		if action != appserver.ActionAgentBindingBind {
			break
		}
		return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
			if len(req.GuardianBindings) > 0 {
				return agentbinding.BindGuardian(doc.AgentBindings, req.GuardianBindings, doc.ModelProfiles)
			}
			return agentbinding.Bind(doc.AgentBindings, req.Binding, doc.ModelProfiles)
		}, nil
	case appserver.ResetAgentBindingRequest:
		if action != appserver.ActionAgentBindingReset {
			break
		}
		return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
			return agentbinding.Reset(doc.AgentBindings, req.Handle)
		}, nil
	case appserver.CreateAgentRoleRequest:
		if action != appserver.ActionAgentRoleCreate {
			break
		}
		return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
			return agentbinding.CreateRole(doc.AgentBindings, req.Role, req.Binding, doc.ModelProfiles)
		}, nil
	case appserver.DeleteAgentRoleRequest:
		if action != appserver.ActionAgentRoleDelete {
			break
		}
		return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
			return agentbinding.DeleteRole(doc.AgentBindings, req.Handle)
		}, nil
	case appserver.AgentBindingSetRequest:
		switch action {
		case appserver.ActionAgentBindingSetSave:
			return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
				return agentbinding.SaveBindingSet(doc.AgentBindings, req.SetName)
			}, nil
		case appserver.ActionAgentBindingSetApply:
			return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
				return agentbinding.ApplyBindingSet(doc.AgentBindings, req.SetName, doc.ModelProfiles)
			}, nil
		case appserver.ActionAgentBindingSetDelete:
			return expectedConfigurationRevision(req.ExpectedRevision), func(doc AppConfig) (agentbinding.Configuration, error) {
				return agentbinding.DeleteBindingSet(doc.AgentBindings, req.SetName)
			}, nil
		}
	}
	return 0, nil, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: Agent binding request/action mismatch for %q", action))
}

func classifyAgentBindingMutationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, configstore.ErrConfigurationRevisionConflict) {
		coded := errorcode.Wrap(errorcode.Conflict, "gatewayapp: Agent binding configuration conflict", err)
		return appserver.NewOutcomeError(appserver.OutcomeConflicted, coded)
	}
	if errorcode.CodeOf(err) == errorcode.Unknown {
		err = errorcode.Wrap(errorcode.Unavailable, "gatewayapp: mutate Agent binding configuration", err)
	}
	return appserver.NewOutcomeError(appserver.OutcomeRejected, err)
}
