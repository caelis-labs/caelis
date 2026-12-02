package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
)

func (r *controllerRun) replaceConfigOptionsLocked(options []ControllerConfigOption) {
	r.configOptions = cloneControllerConfigOptions(options)
	r.mode = firstNonEmpty(currentModeFromConfigOptions(options), r.legacyMode)
	r.modeOptions = preferredControllerModes(options, r.legacyModeOptions)
}

func (r *controllerRun) setControllerOption(ctx context.Context, req SetControllerModeRequest, clock func() time.Time) (ControllerStatus, error) {
	r.mu.Lock()
	acpClient, remoteID, updates := r.client, r.remoteSessionID, r.configUpdates
	option := controllerOptionByID(r.configOptions, req.ConfigID)
	r.mu.Unlock()

	if acpClient == nil || remoteID == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: active controller client is unavailable")
	}
	if option.ID == "" {
		return ControllerStatus{}, fmt.Errorf("ACP controller does not declare config option %q", req.ConfigID)
	}
	var value any = req.Value
	switch option.Type {
	case "boolean":
		switch req.Value {
		case "true":
			value = true
		case "false":
			value = false
		default:
			return ControllerStatus{}, fmt.Errorf("ACP config option %q requires true or false", option.ID)
		}
	case "select":
		if !slices.ContainsFunc(option.Options, func(choice ControllerConfigChoice) bool { return choice.Value == req.Value }) {
			return ControllerStatus{}, fmt.Errorf("ACP config option %q does not declare value %q", option.ID, req.Value)
		}
	default:
		return ControllerStatus{}, fmt.Errorf("ACP config option %q has unsupported type %q", option.ID, option.Type)
	}
	resp, err := acpClient.SetConfigOption(ctx, remoteID, option.ID, value)
	if err != nil {
		return ControllerStatus{}, &ConfigurationEffectError{Err: err}
	}
	return r.confirmControllerOption(req, resp, updates, clock)
}

func (r *controllerRun) confirmControllerOption(req SetControllerModeRequest, resp client.SetSessionConfigOptionResponse, updates uint64, clock func() time.Time) (ControllerStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reported := controllerConfigOptionsFromACP(resp.ConfigOptions)
	if r.configUpdates == updates && resp.ConfigOptions != nil {
		r.replaceConfigOptionsLocked(reported)
		r.updatedAt = clock()
	}
	status := r.controllerStatusLocked(req.SessionRef)
	confirmed := controllerOptionByID(reported, req.ConfigID)
	current := controllerOptionByID(r.configOptions, req.ConfigID)
	if confirmed.CurrentValue != req.Value || current.CurrentValue != req.Value {
		return status, &ConfigurationEffectError{Err: fmt.Errorf("ACP did not confirm %q = %q (current value %q)", req.ConfigID, req.Value, current.CurrentValue)}
	}
	return status, nil
}

func controllerOptionByID(options []ControllerConfigOption, id string) ControllerConfigOption {
	for _, option := range options {
		if option.ID == id {
			return option
		}
	}
	return ControllerConfigOption{}
}
