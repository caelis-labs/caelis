package controladapter

import (
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/controller"
)

func controllerOptionsPresentation(status controller.ControllerStatus) ([]appserver.PresentationConfigOption, *appserver.PresentationModeState) {
	var options []appserver.PresentationConfigOption
	for _, option := range status.ConfigOptions {
		projected := appserver.PresentationConfigOption{
			ID: option.ID, Type: option.Type, Category: option.Category, Name: option.Name,
			Description: option.Description, CurrentValue: option.CurrentValue,
		}
		if option.Type == "boolean" {
			projected.CurrentValue = option.CurrentValue == "true"
		}
		for _, choice := range option.Options {
			projected.Options = append(projected.Options, appserver.PresentationSelectOption{
				Value: choice.Value, Name: choice.Name, Description: choice.Description,
				GroupID: choice.GroupID, GroupName: choice.GroupName,
			})
		}
		options = append(options, projected)
	}
	if !status.LegacyMode || len(status.ModeOptions) == 0 {
		return options, nil
	}
	legacy := &appserver.PresentationModeState{CurrentModeID: status.Mode, Target: appserver.PresentationModeTargetController}
	for _, mode := range status.ModeOptions {
		legacy.AvailableModes = append(legacy.AvailableModes, appserver.PresentationMode{
			ID: mode.ID, Name: mode.Name, Description: mode.Description,
		})
	}
	return options, legacy
}
