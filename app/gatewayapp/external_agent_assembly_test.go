package gatewayapp

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/plugin"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestExternalAgentAssemblyDoesNotOwnModelDefaults(t *testing.T) {
	t.Parallel()

	store := configstore.New(t.TempDir())
	if _, err := store.CompareAndSave(t.Context(), AppConfig{ExternalAgents: controlagents.Configuration{
		Connections: []controlagents.Connection{{
			ID:       "claude",
			Launcher: controlagents.Launcher{Kind: controlagents.LaunchKindPackageExec, Command: "npx", Args: []string{"-y", "claude-agent-acp"}},
		}},
		Agents: []controlagents.Agent{{ID: "claude", Name: "Claude", ConnectionID: "claude"}},
	}}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	stack := &Stack{composition: runtimeComposition{authorities: runtimeHostAuthorities{store: store}}}
	resolved, err := stack.composition.withExternalACPAgents(assembly.ResolvedAssembly{}, stackRuntimeConfig{})
	if err != nil {
		t.Fatalf("withExternalACPAgents() error = %v", err)
	}
	if got, want := len(resolved.Agents), 1; got != want {
		t.Fatalf("len(Agents) = %d, want %d", got, want)
	}
	agent := resolved.Agents[0]
	if agent.Name != "claude" || agent.Command != "npx" || agent.SessionOptions.ModelID != "" || len(agent.SessionOptions.ConfigValues) != 0 {
		t.Fatalf("materialized Agent = %#v", agent)
	}
}

func TestSavedAntigravityPreservesNativePresetAndOmitsObsoleteLaunchers(t *testing.T) {
	for _, command := range []string{"agy", "agy_acp_server.par", "agy_acp_server.exe"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()

			store := configstore.New(t.TempDir())
			launcher := controlagents.Launcher{Kind: controlagents.LaunchKindExecutable, Command: command}
			native := command == "agy"
			if native {
				launcher.Args = []string{"acp"}
			}
			preset := controlagents.Connection{ID: "antigravity", Launcher: launcher}
			custom := controlagents.Connection{ID: controlagents.CustomConnectionID(command, launcher), Launcher: launcher}
			oldRoster, oldProfiles := disconnectTestCatalog(preset, "saved-agent-alias", "default", "other")
			customRoster, customProfiles := disconnectTestCatalog(custom, "custom-peer", "default")
			oldID, customID := oldProfiles.Profiles[0].ID, customProfiles.Profiles[0].ID
			doc := AppConfig{
				SchemaVersion:         configstore.SchemaVersionV2,
				ConfigurationRevision: 7,
				ExternalAgents: controlagents.Configuration{
					Agents:      append(oldRoster.Agents, customRoster.Agents...),
					Connections: append(oldRoster.Connections, customRoster.Connections...),
					Discoveries: append(oldRoster.Discoveries, customRoster.Discoveries...),
				},
				ModelProfiles: modelprofile.Configuration{
					Profiles:         append(oldProfiles.Profiles, customProfiles.Profiles...),
					DefaultProfileID: oldID, DefaultEffort: "none",
				},
				AgentBindings: agentbinding.Configuration{Bindings: []agentbinding.Binding{
					{Handle: agentbinding.HandleReviewer, ProfileID: oldID, Effort: "none"},
					{Handle: agentbinding.HandleOrbit, ProfileID: customID, Effort: "none"},
				}},
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.Path(), raw, 0o600); err != nil {
				t.Fatal(err)
			}

			loaded, err := store.LoadContext(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			wantRoster, wantProfiles := customRoster, customProfiles
			wantBindings := agentbinding.Configuration{Bindings: doc.AgentBindings.Bindings[1:]}
			if native {
				wantRoster, wantProfiles, wantBindings = doc.ExternalAgents, doc.ModelProfiles, doc.AgentBindings
			}
			if want := controlagents.NormalizeConfiguration(wantRoster); !reflect.DeepEqual(loaded.ExternalAgents, want) {
				t.Fatalf("loaded roster = %#v, want %#v", loaded.ExternalAgents, want)
			}
			if want := modelprofile.NormalizeConfiguration(wantProfiles); !reflect.DeepEqual(loaded.ModelProfiles, want) {
				t.Fatalf("loaded profiles = %#v, want %#v", loaded.ModelProfiles, want)
			}
			if want := agentbinding.NormalizeConfiguration(wantBindings); !reflect.DeepEqual(loaded.AgentBindings, want) {
				t.Fatalf("loaded bindings = %#v, want %#v", loaded.AgentBindings, want)
			}
			if loaded.ConfigurationRevision != 7 {
				t.Fatalf("loaded configuration revision = %d, want 7", loaded.ConfigurationRevision)
			}
			composition := &runtimeComposition{authorities: runtimeHostAuthorities{store: store}}
			resolved, err := composition.withExternalACPAgents(assembly.ResolvedAssembly{}, stackRuntimeConfig{})
			if err != nil || len(resolved.Agents) != len(wantRoster.Agents) {
				t.Fatalf("runtime Agents = %#v, %v, want %d Agents", resolved.Agents, err, len(wantRoster.Agents))
			}
			for _, agent := range resolved.Agents {
				if agent.Command != launcher.Command || !reflect.DeepEqual(agent.Args, launcher.Args) {
					t.Fatalf("materialized launcher = %s %v, want %s %v", agent.Command, agent.Args, launcher.Command, launcher.Args)
				}
			}
			persisted, err := os.ReadFile(store.Path())
			if err != nil || string(persisted) != string(raw) {
				t.Fatalf("reading the old configuration changed its file: %v", err)
			}
		})
	}
}

func TestExternalAgentAssemblyRejectsParallelLegacyTargetName(t *testing.T) {
	t.Parallel()

	store := configstore.New(t.TempDir())
	if _, err := store.CompareAndSave(t.Context(), AppConfig{ExternalAgents: controlagents.Configuration{
		Connections: []controlagents.Connection{{ID: "claude", Launcher: controlagents.Launcher{Command: "claude-acp"}}},
		Agents:      []controlagents.Agent{{ID: "claude", ConnectionID: "claude"}},
	}}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	stack := &Stack{composition: runtimeComposition{authorities: runtimeHostAuthorities{store: store}}}
	_, err := stack.composition.withExternalACPAgents(assembly.ResolvedAssembly{Agents: []assembly.AgentConfig{{Name: "claude", Command: "legacy-claude"}}}, stackRuntimeConfig{})
	if err == nil {
		t.Fatal("withExternalACPAgents() error = nil, want duplicate truth rejection")
	}
}

func TestPluginAgentCollisionFailsClosed(t *testing.T) {
	stack := &Stack{}
	_, err := stack.composition.withPluginACPAgents(assembly.ResolvedAssembly{Agents: []assembly.AgentConfig{{
		Name: "opus", Command: "existing-opus",
	}}}, []plugin.AgentRegistration{{
		PluginID: "duplicate-plugin",
		Agent:    plugin.AgentContribution{Name: "opus", Command: "plugin-opus"},
	}})
	if err == nil || !strings.Contains(err.Error(), "conflicts with an existing Agent") {
		t.Fatalf("withPluginACPAgents() error = %v, want explicit collision", err)
	}
}

func TestRuntimeSkipsMalformedPluginAgentButKeepsHealthySibling(t *testing.T) {
	stack := &Stack{}
	registrations := []plugin.AgentRegistration{
		{PluginID: "mixed", Agent: plugin.AgentContribution{Name: "broken"}},
		{PluginID: "mixed", Agent: plugin.AgentContribution{Name: "healthy", Command: "healthy-acp"}},
	}
	got, err := stack.composition.withPluginACPAgents(assembly.ResolvedAssembly{}, registrations)
	if err != nil || len(got.Agents) != 1 || got.Agents[0].Name != "healthy" {
		t.Fatalf("Plugin Agents = %+v, %v", got.Agents, err)
	}
	if _, err := pluginAgentContributionToAssembly("mixed", registrations[0].Agent); err == nil || !strings.Contains(err.Error(), "command is required") {
		t.Fatalf("explicit plugin Agent validation = %v", err)
	}
	registrations[0].Agent = plugin.AgentContribution{Name: "guardian", Command: "conflicting-acp"}
	if _, err := stack.composition.withPluginACPAgents(assembly.ResolvedAssembly{}, registrations); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("reserved Agent identity conflict = %v", err)
	}
}

func TestCustomDirectRoleCollisionFailsClosedAndRollsBack(t *testing.T) {
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{Agents: []assembly.AgentConfig{{
		Name: "research", Command: "existing-research",
	}}})
	profile, err := stack.connectTestModel(ModelConfig{
		Provider: "ollama", API: model.APIOllama, Model: "research-model",
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	revision, err := stack.ControlStatus().ConfigurationRevision(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result, err := stack.AgentCommands().CreateAgentRole(context.Background(), appserver.Principal{ID: stack.composition.authorities.userID}, appserver.CreateAgentRoleRequest{
		WriteBase: appserver.WriteBase{OperationID: "colliding-agent-role", ExpectedRevision: &revision},
		Role:      agentbinding.Role{Handle: "research", Description: "Investigate unfamiliar systems."},
		Binding:   agentbinding.Binding{ProfileID: profile.ID, Effort: profile.Effort.DefaultEffort},
	})
	if err == nil || result.Outcome != appserver.OutcomeRejected {
		t.Fatalf("CreateAgentRole() = %#v, %v; want rejected collision", result, err)
	}
	doc, loadErr := stack.composition.authorities.store.Load()
	if loadErr != nil {
		t.Fatalf("Load() error = %v", loadErr)
	}
	if _, ok := agentbinding.LookupRole(doc.AgentBindings, "research"); ok {
		t.Fatalf("failed custom role mutation was persisted: %#v", doc.AgentBindings.Roles)
	}
	if doc.ConfigurationRevision != revision {
		t.Fatalf("rejected custom role advanced revision to %d, want %d", doc.ConfigurationRevision, revision)
	}
}

func TestExternalAgentAssemblyRejectsProductAndSystemNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"status", "reviewer", "guardian", "self", "breeze", "orbit", "zenith", "local", "main", "kernel", "sandbox", "worker(lina)", "bad name"} {
		t.Run(name, func(t *testing.T) {
			store := configstore.New(t.TempDir())
			_, err := store.CompareAndSave(t.Context(), AppConfig{ExternalAgents: controlagents.Configuration{
				Connections: []controlagents.Connection{{ID: "claude", Launcher: controlagents.Launcher{Command: "claude-acp"}}},
				Agents:      []controlagents.Agent{{ID: name, ConnectionID: "claude"}},
			}})
			if err == nil {
				t.Fatalf("Save(%q) error = nil, want external Agent validation", name)
			}
		})
	}
}

func TestProviderProfileBindingMaterializesFixedDirectHandle(t *testing.T) {
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{})
	runtimeCfg := stack.composition.runtimeProcessSnapshot().runtime
	runtimeCfg.SystemPrompt = "shared base prompt"
	stack.composition.process.config.setRuntime(runtimeCfg)

	profile, err := stack.connectTestModel(ModelConfig{
		Provider: "ollama", API: model.APIOllama, Model: "deepseek-v4-pro",
		ReasoningEffort: "xhigh", DefaultReasoningEffort: "high", ReasoningLevels: []string{"high", "xhigh"},
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(doc.ExternalAgents.Agents) != 0 {
		t.Fatalf("provider connect created synthetic Agents: %#v", doc.ExternalAgents.Agents)
	}
	if _, err := stack.testAgentBindings().BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleBreeze, ProfileID: profile.ID, Effort: "xhigh",
	}); err != nil {
		t.Fatalf("BindAgentBinding() error = %v", err)
	}
	activated := activateFutureAssemblyRuntime(t, stack, "provider-profile-binding")
	var materialized assembly.AgentConfig
	for _, agent := range activated.activeRuntime.Assembly.Agents {
		if agent.Name == string(agentbinding.HandleBreeze) {
			materialized = agent
			break
		}
	}
	if materialized.Command == "" {
		t.Fatalf("future Session assembly does not contain Breeze profile Agent: %#v", activated.activeRuntime.Assembly.Agents)
	}
	if got := materialized.SessionOptions.ModelID; got != profile.Backend.Provider.ModelConfigID {
		t.Fatalf("materialized model session option = %q, want %q", got, profile.Backend.Provider.ModelConfigID)
	}
	if got := materialized.SessionOptions.ConfigValues[acpConfigModeID]; got != "auto-review" {
		t.Fatalf("materialized mode session option = %q, want auto-review", got)
	}
	if got := materialized.SessionOptions.ConfigValues[acpConfigReasoningID]; got != "xhigh" || materialized.SessionOptions.ReasoningEffortConfigID != acpConfigReasoningID {
		t.Fatalf("materialized reasoning session options = %#v, want xhigh", materialized.SessionOptions)
	}
	joined := strings.Join(materialized.Args, " ")
	for _, forbidden := range []string{"-model-profile", "-system-prompt", "-reasoning-effort", "-context-window", "-policy-profile", "-approval-mode", "--embedded"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("materialized managed child args = %#v, contain Host-construction option %q", materialized.Args, forbidden)
		}
	}
	if strings.TrimSpace(materialized.Env[systemSceneEnvKey]) != "" {
		t.Fatalf("model Agent inherited system-scene marker: %#v", materialized.Env)
	}
}

func TestReviewerACPBindingMaterializesHiddenReviewScene(t *testing.T) {
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{})
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	doc.ExternalAgents = controlagents.Configuration{
		Connections: []controlagents.Connection{{
			ID: "claude", Name: "Claude", Launcher: controlagents.Launcher{
				Kind: controlagents.LaunchKindExecutable, Command: "claude-acp", Args: []string{"--stdio"},
			},
		}},
		Agents: []controlagents.Agent{{ID: "claude", Name: "Claude", ConnectionID: "claude"}},
	}
	doc.ModelProfiles.Profiles = append(doc.ModelProfiles.Profiles, modelprofile.ModelProfile{
		ID: "acp:claude:opus", DisplayName: "Claude Opus",
		Backend: modelprofile.Backend{ACP: &modelprofile.ACPBackend{
			AgentID: "claude", RemoteModelID: "Opus-V4", SessionDefaults: map[string]string{"mode": "code"},
		}},
		Effort: modelprofile.EffortCapability{
			DefaultEffort: "high", ACPConfigID: "thought_level",
			Choices: []modelprofile.EffortChoice{{Canonical: "high", WireValue: "high"}, {Canonical: "xhigh", WireValue: "very-high"}},
		},
	})
	if _, err := stack.composition.authorities.store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	stack.composition.invalidateOwnPlacementSnapshot()
	if _, err := stack.testAgentBindings().BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleReviewer, ProfileID: "acp:claude:opus", Effort: "xhigh",
	}); err != nil {
		t.Fatalf("BindAgentBinding(Reviewer ACP) error = %v", err)
	}
	stack.SetBuiltInChildControl("http://127.0.0.1:1234", "token-file")
	activated := activateFutureAssemblyRuntime(t, stack, "reviewer-acp-binding")
	agents := append([]assembly.AgentConfig(nil), activated.activeRuntime.Assembly.Agents...)
	placement, err := activated.resolveControlHandlePlacement(t.Context(), agentbinding.HandleReviewer)
	if err != nil {
		t.Fatal(err)
	}
	resolve := activated.delegationPlacementResolver(activated.activeRuntime)
	spawn := task.SpawnContext{TaskID: "task-review", Handle: "lina", Role: session.ParticipantRoleSidecar}
	spawn.SessionRef.SessionID = "parent"
	background, err := resolve(t.Context(), spawn, task.TargetRequest{Target: task.Target{Selector: "reviewer", Placement: placement}})
	if err != nil {
		t.Fatal(err)
	}
	if background.MCPGrant != nil || len(background.MCPServers) != 0 {
		t.Error("Reviewer received collaboration MCP")
	}
	ordinary, err := resolve(t.Context(), spawn, task.TargetRequest{Target: task.Target{Selector: "orbit", Placement: placement}})
	if err != nil || ordinary.MCPGrant == nil || len(ordinary.MCPServers) == 0 {
		t.Fatalf("ordinary ACP child missing collaboration MCP: %v", err)
	}
	if background.Name != "reviewer" || background.SystemSceneID != "reviewer" {
		t.Fatalf("background Reviewer lost its fixed scene: %#v", background)
	}
	agents = append(agents, background)
	found := 0
	for _, agent := range agents {
		if agent.Name != string(agentbinding.HandleReviewer) {
			continue
		}
		if agent.Command != "claude-acp" || strings.TrimSpace(agent.Env[systemSceneEnvKey]) != string(agentbinding.HandleReviewer) {
			t.Fatalf("Reviewer ACP scene = %#v", agent)
		}
		if agent.SessionOptions.ModelID != "Opus-V4" || agent.SessionOptions.ReasoningEffortConfigID != "thought_level" {
			t.Fatalf("Reviewer ACP session options = %#v", agent.SessionOptions)
		}
		if agent.SessionOptions.ConfigValues["mode"] != "code" || agent.SessionOptions.ConfigValues["thought_level"] != "very-high" {
			t.Fatalf("Reviewer ACP config values = %#v", agent.SessionOptions.ConfigValues)
		}
		found++
	}
	if found != 2 {
		t.Fatalf("runtime assembly = %#v, want foreground and background ACP-backed Reviewer", agents)
	}
}

func TestSystemAgentBindingsApplySelectedModelAndEffort(t *testing.T) {
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{})
	profile, err := stack.connectTestModel(ModelConfig{
		Provider: "ollama", API: model.APIOllama, Model: "reviewer-specialist",
		ReasoningMode: "effort", ReasoningEffort: "high", ReasoningLevels: []string{"high", "xhigh"},
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if _, err := stack.testAgentBindings().BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleReviewer, ProfileID: profile.ID, Effort: "xhigh",
	}); err != nil {
		t.Fatalf("BindAgentBinding(Reviewer) error = %v", err)
	}
	if _, err := stack.testAgentBindings().BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: agentbinding.HandleGuardian, ProfileID: profile.ID, Effort: "xhigh",
	}); err != nil {
		t.Fatalf("BindAgentBinding(Guardian) error = %v", err)
	}
	activated := activateFutureAssemblyRuntime(t, stack, "system-agent-bindings")
	guardian, bound, err := activated.resolveSystemAgentModel(context.Background(), agentbinding.HandleGuardian, 0)
	if err != nil || !bound || guardian.Model == nil || guardian.ReasoningEffort != "xhigh" {
		t.Fatalf("resolveSystemAgentModel(Guardian) = (%#v, %v, %v), want xhigh binding", guardian, bound, err)
	}

	agents := append([]assembly.AgentConfig(nil), activated.activeRuntime.Assembly.Agents...)
	for _, agent := range agents {
		if agent.Name != string(agentbinding.HandleReviewer) {
			continue
		}
		if got := agent.SessionOptions.ModelID; got != profile.Backend.Provider.ModelConfigID {
			t.Fatalf("Reviewer model session option = %q, want %q", got, profile.Backend.Provider.ModelConfigID)
		}
		if got := agent.SessionOptions.ConfigValues[acpConfigReasoningID]; got != "xhigh" || agent.SessionOptions.ReasoningEffortConfigID != acpConfigReasoningID {
			t.Fatalf("Reviewer reasoning session options = %#v, want xhigh", agent.SessionOptions)
		}
		if got := agent.SessionOptions.ConfigValues[acpConfigModeID]; got != "auto-review" {
			t.Fatalf("Reviewer mode session option = %q, want auto-review", got)
		}
		joined := strings.Join(agent.Args, " ")
		for _, forbidden := range []string{"-model-profile", "-reasoning-effort", "-approval-mode", "--embedded"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("Reviewer managed child args = %#v, contain Host-construction option %q", agent.Args, forbidden)
			}
		}
		return
	}
	t.Fatalf("runtime assembly = %#v, want fixed Reviewer", agents)
}

func activateFutureAssemblyRuntime(t *testing.T, stack *Stack, sessionID string) *sessionRuntimeInstance {
	t.Helper()
	started, err := startGatewayAppTestSession(context.Background(), stack, sessionID)
	if err != nil {
		t.Fatalf("start future Session: %v", err)
	}
	activated, _, err := stack.sessionRuntimes.activateSession(context.Background(), started.SessionID)
	if err != nil {
		t.Fatalf("activate future Session: %v", err)
	}
	return activated.instance
}
