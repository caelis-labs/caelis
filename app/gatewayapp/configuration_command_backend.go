package gatewayapp

import (
	"context"
	"errors"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	appserver "github.com/caelis-labs/caelis/control/appserver"
)

func (s *controlCommandBackend) executeConfigurationCommand(ctx context.Context, action appserver.Action, request any) (appserver.CommandResult, error) {
	switch typed := request.(type) {
	case appserver.ConnectModelRequest, appserver.UseModelRequest, appserver.DeleteModelRequest, appserver.DeleteModelsRequest:
		return s.executeHostModelConfigurationCommand(ctx, action, request)
	case appserver.ExperimentalRequest:
		return s.executeExperimentalCommand(ctx, typed)
	case appserver.PolicyRuleRequest:
		return s.executePolicyRuleCommand(ctx, action, typed)
	case appserver.WorkspaceTrustRequest:
		return s.executeWorkspaceTrustCommand(ctx, action, typed)
	}
	req, ok := request.(appserver.SandboxRequest)
	if !ok {
		return appserver.CommandResult{}, configurationRejectedError(
			errorcode.New(errorcode.InvalidArgument, "gatewayapp: invalid configuration command request"),
		)
	}
	switch action {
	case appserver.ActionSandboxBackend:
		revision, err := s.setSandboxBackendAtRevision(ctx, req.Backend, req.ExpectedRevision)
		return configurationCommandResult(revision), classifyConfigurationEffectError(err)
	case appserver.ActionSandboxPrepare, appserver.ActionSandboxReset, appserver.ActionSandboxRefresh:
		return s.runSandboxLifecycleCommand(ctx, action, req.ExpectedRevision)
	default:
		return configurationCommandResult(0), configurationRejectedError(
			errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: unsupported sandbox command %q", action)),
		)
	}
}

// loadConfigurationCommand returns the observed revision for no-ops, rejected
// input and conflicts. A failed read has no revision to report.
func (s *controlCommandBackend) loadConfigurationCommand(ctx context.Context, expected *uint64) (AppConfig, appserver.CommandResult, error) {
	revision := expectedConfigurationRevision(expected)
	doc, err := s.composition.authorities.store.LoadForUpdate(ctx, &revision)
	if err != nil && !errors.Is(err, configstore.ErrConfigurationRevisionConflict) {
		return AppConfig{}, appserver.CommandResult{}, err
	}
	return doc, configurationCommandResult(doc.ConfigurationRevision), err
}

func configurationCommandResult(revision uint64) appserver.CommandResult {
	return appserver.CommandResult{Outcome: appserver.OutcomeCommitted, Revision: revision}
}

func classifyConfigurationPreEffectError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, configstore.ErrConfigurationRevisionConflict) {
		coded := errorcode.Wrap(errorcode.Conflict, "gatewayapp: configuration conflict", err)
		return appserver.NewOutcomeError(appserver.OutcomeConflicted, coded)
	}
	if errorcode.CodeOf(err) == errorcode.Unknown {
		err = errorcode.Wrap(errorcode.Unavailable, "gatewayapp: read configuration revision", err)
	}
	return configurationRejectedError(err)
}

func classifyConfigurationEffectError(err error) error {
	if err == nil {
		return nil
	}
	var outcomeErr *appserver.OutcomeError
	if errors.As(err, &outcomeErr) {
		return err
	}
	return appserver.NewOutcomeError(appserver.OutcomeUnknown, err)
}

func configurationRejectedError(err error) error {
	return appserver.NewOutcomeError(appserver.OutcomeRejected, err)
}
