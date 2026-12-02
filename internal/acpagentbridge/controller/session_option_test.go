package controller

import (
	"testing"
	"time"

	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
)

func TestControllerOptionReadbackKeepsLatestAnnouncement(t *testing.T) {
	run := &controllerRun{legacyMode: "legacy", legacyModeOptions: []ControllerMode{{ID: "legacy"}}}
	run.replaceConfigOptionsLocked([]ControllerConfigOption{{
		ID: "mode", Type: "select", CurrentValue: "default", Options: []ControllerConfigChoice{{Value: "default"}},
	}})
	if len(run.modeOptions) != 1 || run.modeOptions[0].ID != "default" {
		t.Fatalf("standard mode must supersede legacy list: %+v", run.modeOptions)
	}
	run.applySessionUpdateLocked(time.Now, client.ConfigOptionUpdate{ConfigOptions: []client.SessionConfigOption{
		{ID: "fast", Name: "Fast", Type: "boolean", CurrentValue: false},
	}})
	if run.mode != "legacy" || len(run.modeOptions) != 1 || run.modeOptions[0].ID != "legacy" {
		t.Fatalf("legacy mode fallback = %s %+v", run.mode, run.modeOptions)
	}
	response := client.SetSessionConfigOptionResponse{ConfigOptions: []client.SessionConfigOption{
		{ID: "fast", Name: "Fast", Type: "boolean", CurrentValue: true},
	}}
	req := SetControllerModeRequest{ConfigID: "fast", Value: "true"}
	if status, err := run.confirmControllerOption(req, response, run.configUpdates-1, time.Now); !ConfigurationEffectStarted(err) || status.ConfigOptions[0].CurrentValue != "false" {
		t.Fatalf("a stale confirmation overwrote an update: %+v %v", status, err)
	}
	if status, err := run.confirmControllerOption(req, response, run.configUpdates, time.Now); err != nil || status.ConfigOptions[0].CurrentValue != "true" {
		t.Fatalf("confirmed boolean did not reach readback: %+v %v", status, err)
	}
}
