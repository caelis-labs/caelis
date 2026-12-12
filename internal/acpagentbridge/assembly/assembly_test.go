package assembly_test

import (
	"testing"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/memory"
	bridgeassembly "github.com/caelis-labs/caelis/internal/acpagentbridge/assembly"
	assemblyapi "github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestRemovedChoiceDoesNotRewriteSession(t *testing.T) {
	sessions := inmemory.NewStore(inmemory.Config{})
	started, err := sessions.StartSession(t.Context(), session.StartSessionRequest{AppName: "caelis", UserID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	assembly := assemblyapi.ResolvedAssembly{Configs: []assemblyapi.ConfigOption{{
		ID: "effort", DefaultValue: "balanced",
		Options: []assemblyapi.ConfigSelectOption{{Value: "balanced"}, {Value: "deep"}},
	}}}
	cfg := bridgeassembly.ProviderConfig{Assembly: assembly, Sessions: sessions, AppName: "caelis", UserID: "user-1"}
	providers := bridgeassembly.ProvidersFromAssembly(cfg)
	req := acpsdk.SetSessionConfigOptionRequest{ValueId: &acpsdk.SetSessionConfigOptionValueId{
		SessionId: acpsdk.SessionId(started.SessionID), ConfigId: "effort", Value: "deep",
	}}
	if _, err := providers.Config.SetSessionConfigOption(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	// Reload a different declaration over the same Session. A removed option
	// falls back for display, but cannot be selected or erase the saved choice.
	saved, err := sessions.Session(t.Context(), started.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	assembly.Configs[0].Options = []assemblyapi.ConfigSelectOption{{Value: "quick"}, {Value: "balanced"}}
	changed := bridgeassembly.ProvidersFromAssembly(cfg)
	options, err := changed.Config.SessionConfigOptions(t.Context(), started)
	if err != nil || len(options) != 1 || options[0].Select.CurrentValue != "balanced" {
		t.Fatalf("removed choice fallback = %#v, %v", options, err)
	}
	if _, err := changed.Config.SetSessionConfigOption(t.Context(), req); err == nil {
		t.Fatal("accepted a removed value")
	}
	current, err := sessions.Session(t.Context(), started.SessionRef)
	if err != nil || current.Revision != saved.Revision {
		t.Fatalf("fallback or rejected write changed revision %d to %d: %v", saved.Revision, current.Revision, err)
	}
	options, err = providers.Config.SessionConfigOptions(t.Context(), started)
	if err != nil || len(options) != 1 || options[0].Select.CurrentValue != "deep" {
		t.Fatalf("saved choice = %#v, %v", options, err)
	}
}

func TestProvidersFromAssemblyEmptyPreservesAbsentCapabilities(t *testing.T) {
	providers := bridgeassembly.ProvidersFromAssembly(bridgeassembly.ProviderConfig{Sessions: inmemory.NewStore(inmemory.Config{})})
	if providers.Modes != nil || providers.Config != nil {
		t.Fatalf("ProvidersFromAssembly(empty) = %#v, want no capabilities", providers)
	}
}
