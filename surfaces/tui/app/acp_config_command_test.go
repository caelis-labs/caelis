package tuiapp

import (
	"testing"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

func TestACPConfigPickerUsesDeclaredGroupsAndValues(t *testing.T) {
	config := controlprompt.ControllerConfigCommand{Name: "model", Option: appserver.PresentationConfigOption{
		ID: "actual_model", Type: "select", CurrentValue: "exact-1",
		Options: []appserver.PresentationSelectOption{
			{Value: "exact-1", Name: "Current model", GroupID: "vendor-1", GroupName: "Vendor One"},
			{Value: "exact-2", Name: "Other model", GroupID: "vendor-2", GroupName: "Vendor Two"},
		},
	}}
	m := NewModel(Config{NoAnimation: true, controllerConfig: map[string]controlprompt.ControllerConfigCommand{"model": config}})
	m.openSlashArgPicker("model")
	if len(m.slashArgCandidates) != 2 || m.slashArgCandidates[0].Display != "Vendor One" || m.slashArgCandidates[0].Detail != "Current model ✓" || m.isModelPicker() {
		t.Fatalf("group picker = %+v", m.slashArgCandidates)
	}
	m.applySlashArgCompletion()
	if m.slashArgCommand != "model vendor-1" || len(m.slashArgCandidates) != 1 || m.slashArgCandidates[0].Display != "Current model ✓" {
		t.Fatalf("value picker %s = %+v", m.slashArgCommand, m.slashArgCandidates)
	}
	m.applySlashArgCompletion()
	m.syncTextareaFromInput()
	if actual := m.textarea.Value(); actual != "/model vendor-1 exact-1" {
		t.Fatalf("chosen line = %q", actual)
	}
}

func TestACPConfigPickerClearsOnCatalogWithdrawal(t *testing.T) {
	config := controlprompt.ControllerConfigCommand{Name: "fast", Option: appserver.PresentationConfigOption{ID: "actual_fast", Type: "boolean", CurrentValue: false}}
	m := NewModel(Config{NoAnimation: true, controllerConfig: map[string]controlprompt.ControllerConfigCommand{"fast": config}, controllerEpoch: "old"})
	m.openSlashArgPicker("fast")
	if len(m.slashArgCandidates) != 2 || m.slashArgCandidates[0].Display != "Off ✓" {
		t.Fatalf("boolean choices = %+v", m.slashArgCandidates)
	}
	m.handleSetCommandsMsg(SetCommandsMsg{controllerConfig: map[string]controlprompt.ControllerConfigCommand{}, controllerEpoch: "new"})
	if m.slashArgActive || len(m.slashArgCandidates) != 0 {
		t.Fatal("withdrawn configuration remains selectable")
	}
}

func TestSlashPickerIgnoresObsoleteControllerCatalog(t *testing.T) {
	m := NewModel(Config{NoAnimation: true})
	m.viewGeneration = 5
	configs := map[string]controlprompt.ControllerConfigCommand{}
	m.handleSetCommandsMsg(SetCommandsMsg{Commands: []string{"compact", "old"}, viewGeneration: 5, catalogSequence: 10,
		controllerEpoch: "old-epoch", controllerConfig: configs})
	m.handleSetCommandsMsg(SetCommandsMsg{Commands: []string{"status", "new"}, viewGeneration: 5, catalogSequence: 11,
		controllerEpoch: "new-epoch", controllerConfig: configs})
	m.handleSetCommandsMsg(SetCommandsMsg{Commands: []string{"compact", "old"}, viewGeneration: 5, catalogSequence: 10,
		controllerEpoch: "old-epoch", controllerConfig: configs})
	m.handleSetCommandsMsg(SetCommandsMsg{Commands: []string{"compact", "old"}, viewGeneration: 4, catalogSequence: 12,
		controllerEpoch: "other-view", controllerConfig: configs})
	if m.isCommandAvailable("compact") || m.isCommandAvailable("old") || !m.isCommandAvailable("new") {
		t.Fatalf("current commands %v", m.cfg.Commands)
	}
}
