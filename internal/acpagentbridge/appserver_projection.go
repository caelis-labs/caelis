package acpagentbridge

import (
	"context"
	"fmt"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	appserver "github.com/caelis-labs/caelis/control/appserver"
)

// sessionOptions is shared by new, load and resume. Product clients get
// both projections from one snapshot. Direct-runtime conformance can supply
// either reader independently.
func (a *RuntimeAgent) sessionOptions(ctx context.Context, active session.Session) (*acpsdk.SessionModeState, []acpsdk.SessionConfigOption, error) {
	if a.presentationClient != nil {
		snapshot, err := a.presentationClient.PresentationSnapshot(ctx, appserver.PresentationRequest{SessionID: active.SessionID})
		if err != nil {
			return nil, nil, err
		}
		return acpPresentationModes(snapshot.Modes), acpPresentationConfigOptions(snapshot.ConfigOptions), nil
	}
	var modes *acpsdk.SessionModeState
	var options []acpsdk.SessionConfigOption
	var err error
	if a.modes != nil {
		modes, err = a.modes.SessionModes(ctx, active)
		if err != nil {
			return nil, nil, err
		}
	}
	if a.config != nil {
		options, err = a.config.SessionConfigOptions(ctx, active)
	}
	return modes, options, err
}

func acpPresentationModes(state *appserver.PresentationModeState) *acpsdk.SessionModeState {
	if state == nil || state.Target == appserver.PresentationModeTargetApproval {
		return nil
	}
	modes := &acpsdk.SessionModeState{CurrentModeId: acpsdk.SessionModeId(state.CurrentModeID)}
	for _, mode := range state.AvailableModes {
		mapped := acpsdk.SessionMode{Id: acpsdk.SessionModeId(mode.ID), Name: mode.Name}
		if description := strings.TrimSpace(mode.Description); description != "" {
			mapped.Description = &description
		}
		modes.AvailableModes = append(modes.AvailableModes, mapped)
	}
	return modes
}

func acpAvailableCommands(input []appserver.PresentationCommand) []acpsdk.AvailableCommand {
	commands := make([]acpsdk.AvailableCommand, 0, len(input))
	for _, command := range input {
		mapped := acpsdk.AvailableCommand{Name: command.Name, Description: command.Description}
		if command.Input != nil {
			mapped.Input = &acpsdk.AvailableCommandInput{Unstructured: &acpsdk.UnstructuredCommandInput{Hint: command.Input.Hint}}
		}
		commands = append(commands, mapped)
	}
	return commands
}

func acpPresentationConfigOptions(options []appserver.PresentationConfigOption) []acpsdk.SessionConfigOption {
	result := make([]acpsdk.SessionConfigOption, 0, len(options))
	for _, option := range options {
		switch strings.TrimSpace(option.Type) {
		case "select":
			currentValue, ok := option.CurrentValue.(string)
			if !ok {
				continue
			}
			selectOption := acpsdk.SessionConfigOptionSelect{
				Type:         "select",
				Id:           acpsdk.SessionConfigId(option.ID),
				Name:         option.Name,
				CurrentValue: acpsdk.SessionConfigValueId(currentValue),
			}
			applyACPConfigOptionDisplay(&selectOption.Description, &selectOption.Category, option)
			choices := make(acpsdk.SessionConfigSelectOptionsUngrouped, 0, len(option.Options))
			for _, choice := range option.Options {
				mapped := acpsdk.SessionConfigSelectOption{
					Value: acpsdk.SessionConfigValueId(choice.Value),
					Name:  choice.Name,
				}
				if description := strings.TrimSpace(choice.Description); description != "" {
					mapped.Description = &description
				}
				choices = append(choices, mapped)
			}
			selectOption.Options = acpsdk.SessionConfigSelectOptions{Ungrouped: &choices}
			result = append(result, acpsdk.SessionConfigOption{Select: &selectOption})
		}
	}
	return result
}

func applyACPConfigOptionDisplay(description **string, category **acpsdk.SessionConfigOptionCategory, option appserver.PresentationConfigOption) {
	if value := strings.TrimSpace(option.Description); value != "" {
		*description = &value
	}
	if value := strings.TrimSpace(option.Category); value != "" {
		typed := acpsdk.SessionConfigOptionCategory(value)
		*category = &typed
	}
}

func acpSessionConfigMutation(req acpsdk.SetSessionConfigOptionRequest) (sessionID string, configID string, value any, err error) {
	switch {
	case req.ValueId != nil:
		return strings.TrimSpace(string(req.ValueId.SessionId)), strings.TrimSpace(string(req.ValueId.ConfigId)), string(req.ValueId.Value), nil
	case req.Boolean != nil:
		return strings.TrimSpace(string(req.Boolean.SessionId)), strings.TrimSpace(string(req.Boolean.ConfigId)), req.Boolean.Value, nil
	default:
		return "", "", nil, fmt.Errorf("internal/acpagentbridge: session config request has no value")
	}
}
