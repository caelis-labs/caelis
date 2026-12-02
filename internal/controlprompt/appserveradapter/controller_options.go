package appserveradapter

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
)

// ConfigureControllerOption updates the option on the selected ACP Session and
// reads back the controller's current catalog after the command commits.
func (a *SessionClientAdapter) ConfigureControllerOption(ctx context.Context, req appserver.SessionControllerModeRequest) (appserver.AgentStatusSnapshot, error) {
	state, err := a.currentClientSessionState(ctx)
	if err != nil {
		return appserver.AgentStatusSnapshot{}, err
	}
	if state.Controller.Kind != session.ControllerKindACP || state.Controller.EpochID == "" {
		return appserver.AgentStatusSnapshot{}, errors.New("the selected Session has no active ACP controller")
	}
	if req.SessionID != state.SessionID || req.ExpectedControllerEpoch != state.Controller.EpochID {
		return appserver.AgentStatusSnapshot{}, errors.New("the selected ACP Session changed before configuration was sent")
	}
	revision := state.Revision
	req.ExpectedRevision = &revision
	req.OperationID = "controller-option-" + uuid.NewString()
	result, err := a.configClient.ConfigureSessionControllerMode(ctx, req)
	if err != nil {
		return appserver.AgentStatusSnapshot{}, err
	}
	if result.Outcome != appserver.OutcomeCommitted {
		return appserver.AgentStatusSnapshot{}, &appserver.CommandReceiptError{Receipt: result}
	}
	status, err := a.agentClient.AgentStatus(ctx, appserver.AgentRequest{SessionID: state.SessionID, Surface: a.surface})
	if err == nil && (status.SessionID != state.SessionID || status.ControllerEpoch != state.Controller.EpochID) {
		err = errors.New("the ACP controller changed before configuration could be read back")
	}
	if err != nil {
		return appserver.AgentStatusSnapshot{}, &appserver.CommandReceiptError{Receipt: result, Err: err}
	}
	return status, nil
}
