package gatewayapp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

func TestAgentBindingServicePersistsUnifiedProfileBindingForFutureActivation(t *testing.T) {
	store := configstore.New(t.TempDir())
	profile := modelprofile.ModelProfile{
		ID: "acp:claude:opus", DisplayName: "Claude Opus",
		Backend: modelprofile.Backend{ACP: &modelprofile.ACPBackend{AgentID: "claude", RemoteModelID: "opus"}},
		Effort:  modelprofile.EffortCapability{DefaultEffort: "none", Choices: []modelprofile.EffortChoice{{Canonical: "none"}}},
	}
	if _, err := store.CompareAndSave(t.Context(), AppConfig{
		ExternalAgents: controlagents.Configuration{
			Connections: []controlagents.Connection{{ID: "claude", Launcher: controlagents.Launcher{Command: "claude-acp"}}},
			Agents:      []controlagents.Agent{{ID: "claude", Name: "Claude", ConnectionID: "claude"}},
		},
		ModelProfiles: modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}},
	}); err != nil {
		t.Fatal(err)
	}
	stack := &Stack{composition: runtimeComposition{authorities: runtimeHostAuthorities{store: store}}}
	service := stack.testAgentBindings()
	status, err := service.BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleOrbit, ProfileID: profile.ID, Effort: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertAgentBindingTarget(t, status, agentbinding.HandleOrbit, profile.ID)

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	binding, ok := agentbinding.Lookup(loaded.AgentBindings, agentbinding.HandleOrbit)
	if !ok || binding.ProfileID != profile.ID || binding.Effort != "none" {
		t.Fatalf("persisted binding = %#v, ok=%v", binding, ok)
	}

	status, err = service.ResetAgentBinding(context.Background(), agentbinding.HandleOrbit)
	if err != nil {
		t.Fatal(err)
	}
	assertAgentBindingTarget(t, status, agentbinding.HandleOrbit, "")
}

func TestAgentBindingCommandKeepsCommittedRevisionWhenReadbackFails(t *testing.T) {
	stack := newLocalStateTestHost(t)
	profile, err := stack.connectTestModel(ModelConfig{Provider: "ollama", Model: "binding-readback"})
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("directory fsync after rename failed")
	writeCount := installCommittedConfigSaveFault(t, stack, "fsync", fault)
	restore := blockReadAfterCommit(t, stack.composition.authorities.store)
	expected, err := stack.ControlStatus().ConfigurationRevision(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	request := appserver.BindAgentBindingRequest{
		WriteBase: appserver.WriteBase{OperationID: "binding-committed-readback", ExpectedRevision: &expected},
		Binding:   agentbinding.Binding{Handle: agentbinding.HandleOrbit, ProfileID: profile.ID, Effort: profile.Effort.DefaultEffort},
	}
	result, err := stack.AgentCommands().BindAgentBinding(context.Background(), appserver.Principal{ID: stack.composition.authorities.userID}, request)
	if err != nil || result.Outcome != appserver.OutcomeCommitted || result.Revision != expected+1 ||
		!strings.Contains(result.Detail, fault.Error()) {
		t.Fatalf("BindAgentBinding(committed readback failure) = %#v, %v", result, err)
	}
	restore()
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if binding, ok := agentbinding.Lookup(doc.AgentBindings, agentbinding.HandleOrbit); !ok || binding.ProfileID != profile.ID {
		t.Fatalf("persisted binding = %#v, %v", binding, ok)
	}
	status, err := stack.AgentBindings().AgentBindingStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assertAgentBindingTarget(t, status, agentbinding.HandleOrbit, profile.ID)
	replayed, replayErr := stack.AgentCommands().BindAgentBinding(context.Background(), appserver.Principal{ID: stack.composition.authorities.userID}, request)
	if replayErr != nil || replayed != result || writeCount() != 1 {
		t.Fatalf("BindAgentBinding(replay) = %#v, %v writes=%d; want %#v and one write", replayed, replayErr, writeCount(), result)
	}
}

func TestAgentBindingCommandCommitsWithoutRuntimeRefresh(t *testing.T) {
	stack := newLocalStateTestHost(t)
	profile, err := stack.connectTestModel(ModelConfig{Provider: "ollama", Model: "binding-refresh"})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := stack.ControlStatus().ConfigurationRevision(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := stack.AgentCommands().BindAgentBinding(context.Background(), appserver.Principal{ID: stack.composition.authorities.userID}, appserver.BindAgentBindingRequest{
		WriteBase: appserver.WriteBase{OperationID: "binding-refresh-failure", ExpectedRevision: &expected},
		Binding:   agentbinding.Binding{Handle: agentbinding.HandleOrbit, ProfileID: profile.ID, Effort: profile.Effort.DefaultEffort},
	})
	if err != nil || result.Outcome != appserver.OutcomeCommitted || result.Revision != expected+1 {
		t.Fatalf("BindAgentBinding() = %#v, %v", result, err)
	}
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if binding, ok := agentbinding.Lookup(doc.AgentBindings, agentbinding.HandleOrbit); !ok || binding.ProfileID != profile.ID {
		t.Fatalf("committed binding was rolled back: %#v, %v", binding, ok)
	}
}

func TestAgentBindingServicePersistsCustomRoleAndSwitchesNamedSnapshot(t *testing.T) {
	stack := newLocalStateTestHost(t)
	profile, err := stack.connectTestModel(ModelConfig{Provider: "ollama", Model: "binding-role"})
	if err != nil {
		t.Fatal(err)
	}
	service := stack.testAgentBindings()
	status, err := service.CreateAgentRole(context.Background(), agentbinding.Role{
		Handle: "research", Description: "Investigate unfamiliar systems.",
	}, agentbinding.Binding{ProfileID: profile.ID, Effort: profile.Effort.DefaultEffort})
	if err != nil {
		t.Fatal(err)
	}
	assertAgentBindingTarget(t, status, "research", profile.ID)

	if _, err := service.SaveAgentBindingSet(context.Background(), "research-only"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleOrbit, ProfileID: profile.ID, Effort: profile.Effort.DefaultEffort,
	}); err != nil {
		t.Fatal(err)
	}
	status, err = service.ApplyAgentBindingSet(context.Background(), "research-only")
	if err != nil {
		t.Fatal(err)
	}
	assertAgentBindingTarget(t, status, agentbinding.HandleOrbit, "")
	assertAgentBindingTarget(t, status, "research", profile.ID)

	loaded, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if role, ok := agentbinding.LookupRole(loaded.AgentBindings, "research"); !ok || role.Description == "" {
		t.Fatalf("persisted role = %#v, %v", role, ok)
	}
	if set, ok := agentbinding.LookupBindingSet(loaded.AgentBindings, "research-only"); !ok || len(set.Bindings) != 1 {
		t.Fatalf("persisted set = %#v, %v", set, ok)
	}
}

func assertAgentBindingTarget(t *testing.T, status agentbinding.Status, handle agentbinding.Handle, profileID string) {
	t.Helper()
	for _, item := range status.Handles {
		if item.Definition.Handle != handle {
			continue
		}
		if item.Binding.ProfileID != profileID {
			t.Fatalf("handle %q status = %#v, want ModelProfile %q", handle, item, profileID)
		}
		return
	}
	t.Fatalf("handle %q missing from status %#v", handle, status)
}
