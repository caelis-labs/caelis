package gatewayapp

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/spawn"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/placement"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestProfiledControllerKeepsSessionMCPAuthorityOffHostedAdapters(t *testing.T) {
	store, err := sessionprofile.Open(filepath.Join(t.TempDir(), "profiles.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runtime := runtimeComposition{authorities: runtimeHostAuthorities{sessionProfiles: store}}
	for _, tt := range []struct {
		name    string
		tools   []sessionprofile.ToolSet
		servers []sessionprofile.MCPServer
	}{
		{name: "thread", tools: []sessionprofile.ToolSet{sessionprofile.ToolSetCollaboration}},
		{name: "explicit-mcp", tools: []sessionprofile.ToolSet{}, servers: []sessionprofile.MCPServer{
			{Name: "private", Transport: "streamable_http", URL: "https://example.invalid/mcp"},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binding := sessionprofile.Binding{
				Scope: sessionprofile.PrincipalScope("owner"), SessionID: tt.name, CreationDigest: "create",
				Profile: sessionprofile.Profile{Version: "role/1", Model: "model", Execution: "tools-only", ToolsVersion: "tools/1", ToolSets: tt.tools, MCPServers: tt.servers},
			}
			if err := store.PutBinding(t.Context(), binding); err != nil {
				t.Fatal(err)
			}
			cfg, err := runtime.controllerCollaboration(t.Context(), session.SessionRef{SessionID: tt.name}, session.ControllerBinding{}, subagent.AgentConfig{HostedAdapterID: "fixture"})
			if err == nil || !strings.Contains(err.Error(), "local external ACP launcher") || cfg.MCPGrant != nil || len(cfg.MCPServers) != 0 {
				t.Fatalf("hosted ACP setup = %+v, %v", cfg, err)
			}
		})
	}
}

func TestControllerCollaborationPublishesConfiguredDelegationCatalog(t *testing.T) {
	host := newStackForToolTest(t, controlassembly.ResolvedAssembly{})
	native, err := host.connectTestModel(ModelConfig{Provider: "ollama", API: "ollama", Model: "native"})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := host.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	external, profiles := disconnectTestCatalog(agents.Connection{ID: "codex", Name: "Codex", Launcher: agents.Launcher{Kind: agents.LaunchKindHostedAdapter, AdapterID: "codex"}}, "codex", "model")
	doc.ExternalAgents = external
	remote := profiles.Profiles[0]
	doc.ModelProfiles, err = modelprofile.Upsert(doc.ModelProfiles, remote)
	if err != nil {
		t.Fatal(err)
	}
	doc.AgentBindings = agentbinding.Configuration{
		Roles: []agentbinding.Role{{Handle: "research", Description: "Investigate unfamiliar systems."}},
		Bindings: []agentbinding.Binding{
			{Handle: agentbinding.HandleBreeze, ProfileID: native.ID, Effort: "none"},
			{Handle: "research", ProfileID: remote.ID, Effort: "none"},
			{Handle: agentbinding.HandleGuardian, ProfileID: native.ID, Effort: "none"},
		},
	}
	if _, err := host.composition.authorities.store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	host.composition.invalidateOwnPlacementSnapshot()
	host.SetBuiltInChildControl("http://127.0.0.1:1", "unused")
	frozen, err := host.composition.resolveModelProfilePlacement(t.Context(), remote.ID, "none")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := host.composition.controllerCollaboration(t.Context(), session.SessionRef{SessionID: "work"}, session.ControllerBinding{EpochID: "epoch", Placement: frozen}, subagent.AgentConfig{Name: "codex", HostedAdapterID: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.MCPGrant.Close()
	if len(cfg.MCPServers) != 1 || cfg.MCPServers[0].Stdio == nil || cfg.MCPServers[0].Stdio.Name != "caelis" {
		t.Fatal("controller did not register the Caelis collaboration MCP server as caelis")
	}
	var definitions []tool.Definition
	for _, variable := range cfg.MCPServers[0].Stdio.Env {
		if variable.Name == "CAELIS_COLLABORATION_TOOLS" {
			if err := json.Unmarshal([]byte(variable.Value), &definitions); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(definitions) != 6 {
		t.Fatalf("controller definitions = %d, want 6", len(definitions))
	}
	configured, targets, err := host.composition.delegationSpawnConfiguration(placement.SessionContext{ProfileID: remote.ID, Effort: "none"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(spawn.NewWithTargets(configured, targets).Definition())
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range definitions {
		if definition.Name != spawn.ToolName {
			continue
		}
		got, err := json.Marshal(definition)
		if err != nil || string(got) != string(want) {
			t.Fatalf("MCP schema differs from canonical Spawn: %s, want %s (%v)", got, want, err)
		}
		properties := definition.InputSchema["properties"].(map[string]any)
		agents := properties["agent"].(map[string]any)
		choices := agents["enum"].([]any)
		if len(choices) != 3 || !strings.Contains(agents["description"].(string), "research: Investigate unfamiliar systems.") {
			t.Fatalf("missing configured roles or leaked unbound/system role: %#v", agents)
		}
		for _, name := range []string{"self", "breeze", "research"} {
			if _, ok := targets[name]; !ok {
				t.Fatalf("advertised role has no execution target: %s", name)
			}
		}
		return
	}
	t.Fatal("controller omitted StartThread")
}
