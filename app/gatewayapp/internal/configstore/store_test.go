package configstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

func TestAtomicWriteFileCommitBoundary(t *testing.T) {
	t.Parallel()
	fault := errors.New("injected write failure")
	for _, tc := range []struct {
		name      string
		ops       AtomicWriteOps
		committed bool
	}{
		{"temporary file fsync", AtomicWriteOps{SyncFile: func(*os.File) error { return fault }}, false},
		{"rename", AtomicWriteOps{Rename: func(string, string) error { return fault }}, false},
		{"destination chmod", AtomicWriteOps{Chmod: func(path string, mode os.FileMode) error {
			if filepath.Base(path) == "config.json" {
				return fault
			}
			return os.Chmod(path, mode)
		}}, true},
		{"directory fsync", AtomicWriteOps{FsyncDir: func(string) error { return fault }}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := atomicWriteFile(path, []byte("new"), 0o600, tc.ops)
			if !errors.Is(err, fault) || WriteCommitted(err) != tc.committed {
				t.Fatalf("write = %v, committed = %t, want %v/%t", err, WriteCommitted(err), fault, tc.committed)
			}
			want := "old"
			if tc.committed {
				want = "new"
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Fatalf("destination = %q, %v, want %q", got, err, want)
			}
			if matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".config.json.*.tmp")); err != nil || len(matches) != 0 {
				t.Fatalf("temporary files = %v, %v", matches, err)
			}
		})
	}
}

func TestStorePersistsManagedCredentialReferenceWithoutCredentialMaterial(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := New(root)
	model := modelconfig.NormalizeConfig(modelconfig.Config{
		Provider:      "openai-codex",
		API:           modelconfig.DefaultAPIForProvider("openai-codex"),
		Model:         "gpt-5.5",
		BaseURL:       modelconfig.CodexOAuthBaseURL,
		CredentialRef: modelconfig.CodexOAuthCredentialRef,
	})
	profile := testProviderProfile(model, "none")
	if _, err := store.CompareAndSave(t.Context(), AppConfig{
		Models:        PersistedModelConfig{DefaultID: model.ID, Configs: []modelconfig.Config{model}},
		ModelProfiles: modelprofile.Configuration{DefaultProfileID: profile.ID, Profiles: []modelprofile.ModelProfile{profile}},
	}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatalf("ReadFile(config.json) error = %v", err)
	}
	if !strings.Contains(string(raw), `"credential_ref": "codex:default"`) || !strings.Contains(string(raw), `"provider_endpoints"`) {
		t.Fatalf("persisted config = %s", raw)
	}
	if strings.Contains(string(raw), `"default_model_id"`) || strings.Contains(string(raw), `"default_alias"`) {
		t.Fatalf("persisted config contains redundant model default identities: %s", raw)
	}
	if !strings.Contains(string(raw), `"default_profile_id"`) || !strings.Contains(string(raw), `"default_effort": "none"`) {
		t.Fatalf("persisted config is missing the canonical default profile selection: %s", raw)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(loaded.Models.ProviderEndpoints) != 1 || loaded.Models.ProviderEndpoints[0].CredentialRef != modelconfig.CodexOAuthCredentialRef || loaded.Models.ProviderEndpoints[0].Token != "" {
		t.Fatalf("loaded managed provider endpoint = %#v", loaded.Models.ProviderEndpoints)
	}
}

func TestStoreModelDefaultAuthority(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		legacyDefault   bool
		profileSelected bool
		modelEffort     string
		wantEffort      string
	}{
		{"legacy model identity", true, false, "", "none"},
		{"legacy selected effort", true, true, "high", "high"},
		{"current profile ignores model effort", false, true, "high", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := New(t.TempDir())
			model := modelconfig.NormalizeConfig(modelconfig.Config{
				Provider: "ollama", Model: "fixture", ReasoningEffort: tc.modelEffort,
				DefaultReasoningEffort: "none", ReasoningLevels: []string{"none", "high"},
			})
			profile := testProviderProfile(model, "none")
			profile.Effort.Choices = append(profile.Effort.Choices, modelprofile.EffortChoice{Canonical: "high", WireValue: "high"})
			doc := AppConfig{
				Models: PersistedModelConfig{
					ProviderEndpoints: []modelconfig.ProviderEndpointConfig{modelconfig.ProviderEndpointFromConfig(model)},
					Configs:           []modelconfig.Config{model},
				},
				ModelProfiles: modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}},
			}
			if tc.legacyDefault {
				doc.Models.DefaultAlias = model.Alias
				doc.Models.DefaultID = model.ID
			}
			if tc.profileSelected {
				doc.ModelProfiles.DefaultProfileID = profile.ID
			}
			if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
				t.Fatal(err)
			}
			loaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if loaded.ModelProfiles.DefaultProfileID != profile.ID || loaded.ModelProfiles.DefaultEffort != tc.wantEffort {
				t.Fatalf("selection = %+v, want %q/%s", loaded.ModelProfiles, profile.ID, tc.wantEffort)
			}
			if loaded.Models.DefaultID != "" || loaded.Models.DefaultAlias != "" {
				t.Fatalf("legacy defaults survived promotion: %#v", loaded.Models)
			}
		})
	}
}

func TestStoreRoundTripsDefaultFastModeThroughModelProfiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := New(root)
	doc := Normalize(currentValidationFixture())
	doc.ModelProfiles.DefaultFastMode = true
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	profile, ok := modelprofile.Lookup(loaded.ModelProfiles, loaded.ModelProfiles.DefaultProfileID)
	if !ok || !loaded.ModelProfiles.DefaultFastMode || !profile.SupportsFast() {
		t.Fatalf("lost fast default or capability: %#v", loaded.ModelProfiles)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Models        map[string]json.RawMessage
		ModelProfiles modelprofile.Configuration `json:"model_profiles"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Models["default_fast_mode"] != nil || !saved.ModelProfiles.DefaultFastMode {
		t.Fatal("fast selection must be stored only in model_profiles")
	}
	if len(saved.ModelProfiles.Profiles) != 1 || saved.ModelProfiles.Profiles[0].SupportsFast() {
		t.Fatal("saved provider profile duplicates derived speed choices")
	}
	if !doc.ModelProfiles.Profiles[0].SupportsFast() {
		t.Fatal("saving a detached configuration cleared the caller's capabilities")
	}
}

func TestStoreRejectsCredentialMaterialEvenAlongsideOpaqueReference(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*modelconfig.Config){
		"token":        func(configured *modelconfig.Config) { configured.Token = "must-not-persist" },
		"persist flag": func(configured *modelconfig.Config) { configured.PersistToken = true },
	} {
		t.Run(name, func(t *testing.T) {
			configured := modelconfig.Config{
				Provider: "deepseek", Model: "reasoner", CredentialRef: "apikey:deepseek:test",
			}
			mutate(&configured)
			_, err := New(t.TempDir()).CompareAndSave(t.Context(), AppConfig{Models: PersistedModelConfig{Configs: []modelconfig.Config{configured}}})
			if err == nil || !strings.Contains(err.Error(), "credential store") {
				t.Fatalf("CompareAndSave() error = %v, want credential-store boundary", err)
			}
		})
	}
}

func TestStorePersistsExternalAgentAndACPModelProfile(t *testing.T) {
	t.Parallel()

	store := New(t.TempDir())
	profile := modelprofile.ModelProfile{
		ID: "acp:claude:opus", DisplayName: "Claude Opus",
		Backend: modelprofile.Backend{ACP: &modelprofile.ACPBackend{
			AgentID: "claude", RemoteModelID: "claude-opus-4-8", SessionDefaults: map[string]string{"mode": "code"},
		}},
		Effort: modelprofile.EffortCapability{DefaultEffort: "xhigh", ACPConfigID: "effort", Choices: []modelprofile.EffortChoice{{Canonical: "xhigh", WireValue: "max"}}},
		Speed: modelprofile.SpeedCapability{DefaultSpeed: "standard", ACPConfigID: "service_tier", Choices: []modelprofile.SpeedChoice{
			{Canonical: "standard", WireValue: "Balanced"},
			{Canonical: "fast", WireValue: "Express"},
		}},
	}
	doc := AppConfig{ExternalAgents: controlagents.Configuration{
		Connections: []controlagents.Connection{{
			ID: "claude",
			Launcher: controlagents.Launcher{
				Kind:    controlagents.LaunchKindPackageExec,
				Command: "npx",
				Args:    []string{"-y", "claude-agent-acp"},
			},
		}},
		Agents: []controlagents.Agent{{
			ID:           "claude",
			ConnectionID: "claude",
		}},
	}, ModelProfiles: modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}}}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	agent, connection, err := controlagents.ResolveAgent(loaded.ExternalAgents, "claude")
	if err != nil {
		t.Fatalf("ResolveAgent() error = %v", err)
	}
	loadedProfile, ok := modelprofile.Lookup(loaded.ModelProfiles, profile.ID)
	if speed, ok := loadedProfile.WireSpeed("fast"); !ok || speed != "Express" || loadedProfile.Speed.ACPConfigID != "service_tier" {
		t.Fatalf("lost ACP-negotiated speed options: %+v", loadedProfile.Speed)
	}
	if connection.Launcher.Command != "npx" || agent.ConnectionID != connection.ID || !ok || loadedProfile.Backend.ACP.SessionDefaults["mode"] != "code" {
		t.Fatalf("loaded external Agent/profile = %#v %#v %#v", agent, connection, loadedProfile)
	}
}

func TestStorePersistsAdditiveAgentRolesAndSetsWithoutSchemaMigration(t *testing.T) {
	t.Parallel()

	store := New(t.TempDir())
	model := modelconfig.NormalizeConfig(modelconfig.Config{
		Provider:        "openai-codex",
		Model:           "gpt-5.6-luna",
		ReasoningMode:   "effort",
		ReasoningLevels: []string{"low", "medium", "high", "xhigh"},
	})
	profile := testProviderProfile(model, "high")
	bindings, err := agentbinding.Bind(agentbinding.Configuration{}, agentbinding.Binding{
		Handle: agentbinding.HandleOrbit, ProfileID: profile.ID, Effort: "high",
	}, modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}})
	if err != nil {
		t.Fatalf("BindAgent() error = %v", err)
	}
	bindings, err = agentbinding.CreateRole(bindings, agentbinding.Role{
		Handle: "research", Description: "Investigate unfamiliar systems.",
	}, agentbinding.Binding{ProfileID: profile.ID, Effort: "high"}, modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}})
	if err != nil {
		t.Fatalf("CreateRole() error = %v", err)
	}
	bindings, err = agentbinding.SaveBindingSet(bindings, "deep-work")
	if err != nil {
		t.Fatalf("SaveBindingSet() error = %v", err)
	}
	doc := AppConfig{
		Models:        PersistedModelConfig{DefaultID: model.ID, Configs: []modelconfig.Config{model}},
		ModelProfiles: modelprofile.Configuration{DefaultProfileID: profile.ID, Profiles: []modelprofile.ModelProfile{profile}},
		AgentBindings: bindings,
	}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	resolved, ok := agentbinding.Lookup(loaded.AgentBindings, agentbinding.HandleOrbit)
	if !ok || resolved.ProfileID != profile.ID || resolved.Effort != "high" {
		t.Fatalf("loaded binding = %#v, %v", resolved, ok)
	}
	if loaded.SchemaVersion != SchemaVersionV2 {
		t.Fatalf("SchemaVersion = %d, want unchanged v2", loaded.SchemaVersion)
	}
	if role, ok := agentbinding.LookupRole(loaded.AgentBindings, "research"); !ok || role.Description == "" {
		t.Fatalf("loaded custom role = %#v, %v", role, ok)
	}
	if set, ok := agentbinding.LookupBindingSet(loaded.AgentBindings, "deep-work"); !ok || len(set.Bindings) != 2 {
		t.Fatalf("loaded binding set = %#v, %v", set, ok)
	}

	loaded.ModelProfiles = modelprofile.Configuration{}
	if _, err := store.CompareAndSave(t.Context(), loaded); err == nil || !strings.Contains(err.Error(), "unknown profile") {
		t.Fatalf("CompareAndSave(stale binding) error = %v, want unknown profile", err)
	}
}

func testProviderProfile(model modelconfig.Config, effort string) modelprofile.ModelProfile {
	choices := []modelprofile.EffortChoice{{Canonical: effort, WireValue: effort}}
	if effort == "none" {
		choices[0].WireValue = "none"
	}
	return modelprofile.ModelProfile{
		ID: modelprofile.BuildProviderID(model.ID), DisplayName: model.ID,
		Backend: modelprofile.Backend{Provider: &modelprofile.ProviderBackend{ModelConfigID: model.ID}},
		Effort:  modelprofile.EffortCapability{DefaultEffort: effort, Choices: choices},
	}
}

func TestNormalizeBackendAcceptsWindowsAliases(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"windows", "windows-restricted-token", "windows-elevated", "windows_elevated", "windows elevated", "elevated"} {
		got, err := NormalizeBackend(input)
		if err != nil {
			t.Fatalf("NormalizeBackend(%q) error = %v", input, err)
		}
		if got != "windows" {
			t.Fatalf("NormalizeBackend(%q) = %q, want windows", input, got)
		}
	}
}

func TestNormalizeBackendAcceptsHost(t *testing.T) {
	t.Parallel()

	got, err := NormalizeBackend("host")
	if err != nil {
		t.Fatalf("NormalizeBackend(host) error = %v", err)
	}
	if got != "host" {
		t.Fatalf("NormalizeBackend(host) = %q, want host", got)
	}
}

func TestStoreRepairsUnsupportedSandboxOnUpgrade(t *testing.T) {
	for _, version := range []int{1, SchemaVersionV2} {
		for _, backend := range []string{"Landlock", "retired-backend"} {
			t.Run(fmt.Sprintf("schema%d/%s", version, backend), func(t *testing.T) {
				store := New(t.TempDir())
				raw := fmt.Sprintf(`{"schema_version":%d,"sandbox":{"requested_type":%q,"helper_path":"old-helper","writable_roots":["work"],"network_enabled":false}}`, version, backend)
				if err := os.WriteFile(store.Path(), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
				doc, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				check := func(cfg SandboxConfig) {
					t.Helper()
					if cfg.RequestedType != "auto" || cfg.HelperPath != "" || len(cfg.WritableRoots) != 1 || cfg.WritableRoots[0] != "work" || cfg.NetworkEnabled == nil || *cfg.NetworkEnabled {
						t.Fatalf("repaired sandbox = %#v", cfg)
					}
				}
				check(doc.Sandbox)
				if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
					t.Fatal(err)
				}
				disk, err := os.ReadFile(store.Path())
				if err != nil {
					t.Fatal(err)
				}
				var saved AppConfig
				if err := json.Unmarshal(disk, &saved); err != nil {
					t.Fatal(err)
				}
				check(saved.Sandbox)
				if _, err := NormalizeBackend(backend); err == nil {
					t.Fatal("explicit unsupported selection was accepted")
				}
			})
		}
	}
}
