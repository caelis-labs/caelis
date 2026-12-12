package gatewayapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	sessionmemory "github.com/caelis-labs/caelis/agent-sdk/session/memory"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/mcpconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/workspacetrust"
)

func TestAppConfigStoreRejectsCredentialMaterial(t *testing.T) {
	t.Parallel()

	for name, configured := range map[string]ModelConfig{
		"token": {Provider: "deepseek", Model: "reasoner", Token: "secret"},
		"flag":  {Provider: "deepseek", Model: "reasoner", PersistToken: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			_, err := configstore.New(root).CompareAndSave(t.Context(), AppConfig{Models: persistedModelConfig{Configs: []ModelConfig{configured}}})
			if err == nil || !strings.Contains(err.Error(), "credential store") {
				t.Fatalf("CompareAndSave() error = %v, want credential-store diagnostic", err)
			}
			if _, statErr := os.Stat(filepath.Join(root, "config.json")); !os.IsNotExist(statErr) {
				t.Fatalf("config file after rejected write: %v", statErr)
			}
		})
	}
}

func TestNewLocalStackUsesModelProfileWithoutMutatingConfigOrCredential(t *testing.T) {
	root := t.TempDir()
	secret := "startup-secret"
	workspace := t.TempDir()
	stack, err := newTestLocalStack(Config{
		StoreDir: root, WorkspaceKey: "credential-test", WorkspaceCWD: workspace,
		Sandbox: SandboxConfig{RequestedType: "host"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stack.connectTestModel(ModelConfig{
		Provider: "ollama", API: model.APIOllama, Model: "default-model",
	}); err != nil {
		t.Fatal(err)
	}
	profile, err := stack.connectTestModel(ModelConfig{
		Provider:               "deepseek",
		API:                    model.APIDeepSeek,
		Model:                  "reasoner",
		Token:                  secret,
		ReasoningLevels:        []string{"none", "high"},
		DefaultReasoningEffort: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	var credentialRef string
	for _, endpoint := range doc.Models.ProviderEndpoints {
		if endpoint.Provider == "deepseek" {
			credentialRef = endpoint.CredentialRef
		}
	}
	if credentialRef == "" || !strings.HasPrefix(credentialRef, "apikey:") {
		t.Fatalf("persisted provider endpoints = %#v, want DeepSeek opaque credential reference", doc.Models.ProviderEndpoints)
	}
	configBefore := readConfigFileForTest(t, root)
	credentials, err := credentialstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	sourceBefore, err := credentials.LookupSource(context.Background(), credentialRef)
	if err != nil || sourceBefore.APIKey != secret {
		t.Fatalf("credential source before restart = %#v, %v", sourceBefore, err)
	}
	if err := stack.Close(); err != nil {
		t.Fatal(err)
	}

	child, err := newTestLocalStack(Config{
		StoreDir: root, WorkspaceKey: "credential-child", WorkspaceCWD: workspace,
		ModelProfileID: profile.ID, ModelProfileEffort: "high",
		Sandbox: SandboxConfig{RequestedType: "host"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if child.composition.activeRuntime.ModelProfileID != profile.ID ||
		child.composition.activeRuntime.ModelProfileEffort != "high" ||
		child.composition.activeRuntime.Model.ID != profile.Backend.Provider.ModelConfigID ||
		child.composition.activeRuntime.Model.CredentialRef != credentialRef {
		t.Fatalf("child runtime profile/model = %q / %#v, want %q", child.composition.activeRuntime.ModelProfileID, child.composition.activeRuntime.Model, profile.ID)
	}
	self, ok := agentConfigForToolTest(child.composition.activeRuntime.Assembly.Agents, "self")
	if !ok {
		t.Fatalf("child self agent missing from assembly: %#v", child.composition.activeRuntime.Assembly.Agents)
	}
	if got := self.SessionOptions.ModelID; got != profile.Backend.Provider.ModelConfigID {
		t.Fatalf("child self model session option = %q, want %q", got, profile.Backend.Provider.ModelConfigID)
	}
	if got := self.SessionOptions.ConfigValues[acpConfigReasoningID]; got != "high" || self.SessionOptions.ReasoningEffortConfigID != acpConfigReasoningID {
		t.Fatalf("child self reasoning session options = %#v, want high", self.SessionOptions)
	}
	if got := self.SessionOptions.ConfigValues[acpConfigModeID]; got != "auto-review" {
		t.Fatalf("child self mode session option = %q, want auto-review", got)
	}
	if child.composition.lookup.DefaultID() == child.composition.activeRuntime.Model.ID {
		t.Fatalf("test setup did not preserve a distinct global default: lookup=%q selected=%q", child.composition.lookup.DefaultID(), child.composition.activeRuntime.Model.ID)
	}
	if got := runtimeDefaultModelAlias(child.composition.activeRuntime, child.composition.lookup); got != profile.Backend.Provider.ModelConfigID {
		t.Fatalf("runtimeDefaultModelAlias() = %q, want selected profile model %q", got, profile.Backend.Provider.ModelConfigID)
	}
	if got := child.Models().EffectiveAlias(); got != child.composition.activeRuntime.Model.Alias {
		t.Fatalf("EffectiveAlias() = %q, want startup-selected alias %q", got, child.composition.activeRuntime.Model.Alias)
	}
	if got := child.Models().EffectiveEffort(); got != "high" {
		t.Fatalf("EffectiveEffort() = %q, want high", got)
	}
	report, err := child.ControlStatus().Doctor(context.Background(), DoctorRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if report.ActiveModelAlias != child.composition.activeRuntime.Model.Alias || report.ActiveModel != child.composition.activeRuntime.Model.Model {
		t.Fatalf("Doctor active model = %#v, want startup-selected %#v", report, child.composition.activeRuntime.Model)
	}
	noneConfig, err := resolveRuntimeProviderProfile(doc.ModelProfiles, child.composition.lookup, profile.ID, "none")
	if err != nil {
		t.Fatal(err)
	}
	if noneConfig.ReasoningEffort != "none" {
		t.Fatalf("explicit none profile effort resolved to %q", noneConfig.ReasoningEffort)
	}
	noneResolution, err := child.composition.lookup.ResolveModelConfig(context.Background(), noneConfig, 0)
	if err != nil {
		t.Fatal(err)
	}
	if noneResolution.ReasoningEffort != "none" {
		t.Fatalf("explicit none model resolution effort = %q", noneResolution.ReasoningEffort)
	}
	configAfter := readConfigFileForTest(t, root)
	if configAfter != configBefore {
		t.Fatalf("runtime startup rewrote config:\nbefore:\n%s\nafter:\n%s", configBefore, configAfter)
	}
	sourceAfter, err := credentials.LookupSource(context.Background(), credentialRef)
	if err != nil || sourceAfter != sourceBefore {
		t.Fatalf("credential source after restart = %#v, %v; want %#v", sourceAfter, err, sourceBefore)
	}
	if strings.Contains(configAfter, secret) || strings.Contains(configAfter, `"token"`) || strings.Contains(configAfter, `"token_env"`) {
		t.Fatalf("config persisted credential material:\n%s", configAfter)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(root, "config.json"))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("config permissions = %#o, want 0600", info.Mode().Perm())
		}
	}
}

func TestNewLocalStackRejectsRuntimeModelOverrideBeforeStateMutation(t *testing.T) {
	root := t.TempDir()
	_, err := newTestLocalStack(Config{
		StoreDir: root, WorkspaceKey: "rejected-runtime-model", WorkspaceCWD: t.TempDir(),
		Model: ModelConfig{
			Provider: "deepseek", API: model.APIDeepSeek, Model: "deepseek-v4-pro", Token: "must-not-write",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "runtime model overrides are unsupported") {
		t.Fatalf("NewLocalStack(runtime model) error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "config.json")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected runtime model created config state: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "providers", "credentials")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected runtime model created credential state: %v", statErr)
	}
}

func TestLegacyMigrationDoesNotCreateEnvironmentCredential(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{
  "models": {
    "default_alias": "deepseek/reasoner",
    "configs": [
      {
        "alias": "deepseek/reasoner",
        "provider": "deepseek",
        "api": "deepseek",
        "model": "deepseek-reasoner",
        "token_env": "DEEPSEEK_API_KEY"
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}
	store := configstore.New(root)
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Models.ProviderEndpoints) != 1 || doc.Models.ProviderEndpoints[0].CredentialRef != "" {
		t.Fatalf("migrated provider endpoints = %#v, want environment auth discarded", doc.Models.ProviderEndpoints)
	}
	persisted := readConfigFileForTest(t, root)
	if strings.Contains(persisted, "DEEPSEEK_API_KEY") || !strings.Contains(persisted, `"schema_version": 2`) {
		t.Fatalf("migrated AppConfig = %s", persisted)
	}
	if _, err := os.Stat(filepath.Join(root, "providers", "credentials")); !os.IsNotExist(err) {
		t.Fatalf("environment credential directory exists after migration: %v", err)
	}
}

func TestAppConfigStoreDoesNotPersistImplicitSandboxNetworkDefault(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := configstore.New(root)
	if _, err := store.CompareAndSave(t.Context(), AppConfig{}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}

	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if doc.Sandbox.NetworkEnabled != nil {
		t.Fatalf("Sandbox.NetworkEnabled = %#v, want unset persisted config value", doc.Sandbox.NetworkEnabled)
	}
	effective := configstore.DefaultSandboxConfig(doc.Sandbox)
	if effective.NetworkEnabled == nil || !*effective.NetworkEnabled {
		t.Fatalf("effective Sandbox.NetworkEnabled = %#v, want semantic true default", effective.NetworkEnabled)
	}
	assertConfigSandboxNetworkUnset(t, filepath.Join(root, "config.json"))
}

func TestAppConfigStoreLoadsManualSandboxNetworkDisabled(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{"sandbox":{"network_enabled":false}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}

	store := configstore.New(root)
	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if doc.Sandbox.NetworkEnabled == nil || *doc.Sandbox.NetworkEnabled {
		t.Fatalf("Sandbox.NetworkEnabled = %#v, want manual false", doc.Sandbox.NetworkEnabled)
	}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	persisted := readConfigFileForTest(t, root)
	if !strings.Contains(persisted, `"network_enabled": false`) {
		t.Fatalf("config = %s, want manual false retained", persisted)
	}
}

func TestAppConfigStoreNormalizesRuntimeConfig(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{"runtime":{"approval_mode":"auto","policy_profile":"workspace_write"}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}

	store := configstore.New(root)
	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if doc.Runtime.ApprovalMode != "auto-review" {
		t.Fatalf("Runtime.ApprovalMode = %q, want auto-review", doc.Runtime.ApprovalMode)
	}
	if doc.Runtime.PolicyProfile != "workspace-write" {
		t.Fatalf("Runtime.PolicyProfile = %q, want workspace-write", doc.Runtime.PolicyProfile)
	}

	doc.Runtime = RuntimeConfig{ApprovalMode: "manual", PolicyProfile: "auto-review"}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	persisted := readConfigFileForTest(t, root)
	if !strings.Contains(persisted, `"approval_mode": "manual"`) {
		t.Fatalf("config = %s, want manual approval mode retained", persisted)
	}
	if strings.Contains(persisted, `"policy_profile": "auto-review"`) {
		t.Fatalf("config = %s, want legacy approval mode removed from policy profile", persisted)
	}
}

func TestAppConfigStoreDefaultsRuntimeApprovalModeToAutoReview(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := configstore.New(root)
	if _, err := store.CompareAndSave(t.Context(), AppConfig{}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}

	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if doc.Runtime.ApprovalMode != "auto-review" {
		t.Fatalf("Runtime.ApprovalMode = %q, want auto-review", doc.Runtime.ApprovalMode)
	}
	raw := readConfigFileForTest(t, root)
	if !strings.Contains(raw, `"approval_mode": "auto-review"`) {
		t.Fatalf("config = %s, want explicit auto-review runtime default", raw)
	}
}

func TestAppConfigStoreIgnoresIntermediateConnectionsConfig(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{
  "models": {
    "connections": [
      {
        "id": "xiaomi@token-plan-cn",
        "provider": "xiaomi",
        "endpoint_id": "token-plan-cn",
        "api": "mimo",
        "base_url": "https://token-plan-cn.xiaomimimo.com/v1",
        "token_env": "MIMO_TOKEN_PLAN_API_KEY"
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}
	store := configstore.New(root)
	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(doc.Models.ProviderEndpoints) != 0 {
		t.Fatalf("provider endpoints loaded from intermediate connections = %#v, want none", doc.Models.ProviderEndpoints)
	}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	persisted := readConfigFileForTest(t, root)
	if strings.Contains(persisted, `"connections"`) || strings.Contains(persisted, "MIMO_TOKEN_PLAN_API_KEY") {
		t.Fatalf("config persisted intermediate connections data:\n%s", persisted)
	}
}

func TestAppConfigStoreMigratesRecognizableLegacyUppercaseModelConfig(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{
  "models": {
    "default_alias": "deepseek/deepseek-v4-flash",
    "configs": [
      {
        "Alias": "deepseek/deepseek-v4-flash",
        "Provider": "deepseek",
        "API": "deepseek",
        "Model": "deepseek-v4-flash",
        "BaseURL": "https://api.deepseek.com/v1",
        "Token": "legacy-token",
        "PersistToken": true,
        "AuthType": "api_key"
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}
	doc, err := LoadAppConfig(root)
	if err != nil {
		t.Fatalf("LoadAppConfig() error = %v", err)
	}
	if doc.SchemaVersion != configstore.SchemaVersionV2 || len(doc.Models.Configs) != 1 || len(doc.Models.ProviderEndpoints) != 1 || len(doc.ModelProfiles.Profiles) != 1 {
		t.Fatalf("LoadAppConfig() = %#v, want one migrated provider profile", doc)
	}
	if got := readConfigFileForTest(t, root); strings.Contains(got, "legacy-token") || !strings.Contains(got, `"schema_version": 2`) {
		t.Fatalf("migrated AppConfig = %s", got)
	}
	backup, err := os.ReadFile(filepath.Join(root, "config.json.v1.bak"))
	if err != nil || string(backup) != raw {
		t.Fatalf("legacy backup = %q, %v; want original bytes", backup, err)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(root, "config.json.v1.bak"))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("legacy backup permissions = %#o, want 0600", info.Mode().Perm())
		}
	}
	credentials, err := credentialstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	source, err := credentials.LookupSource(context.Background(), doc.Models.ProviderEndpoints[0].CredentialRef)
	if err != nil || source.APIKey != "legacy-token" {
		t.Fatalf("credential source = %#v, %v", source, err)
	}
}

func TestAppConfigStoreIgnoresUnrecognizedLegacyUppercaseModelsKey(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("MkdirAll(root) error = %v", err)
	}
	raw := `{
  "Models": {
    "default_alias": "deepseek/deepseek-v4-flash"
  }
}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile(config.json) error = %v", err)
	}
	doc, err := LoadAppConfig(root)
	if err != nil {
		t.Fatalf("LoadAppConfig() error = %v", err)
	}
	if doc.SchemaVersion != configstore.SchemaVersionV2 || len(doc.Models.Configs) != 0 {
		t.Fatalf("LoadAppConfig() = %#v, want empty current configuration", doc)
	}
	if got := readConfigFileForTest(t, root); got != raw {
		t.Fatalf("legacy file was rewritten:\n%s", got)
	}
	replacement := configstore.New(root)
	if _, err := replacement.CompareAndSave(t.Context(), AppConfig{}); err != nil {
		t.Fatalf("Save(current replacement) error = %v", err)
	}
	backup, err := os.ReadFile(filepath.Join(root, "config.json.v1.bak"))
	if err != nil || string(backup) != raw {
		t.Fatalf("explicit replacement backup = %q, %v; want original bytes", backup, err)
	}
}

func TestHostConfiguresModelAfterUnusableLegacyAppConfig(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		raw                  string
		expectRestrictedSave bool
	}{
		{name: "reserved agent", raw: `{
			"schema_version": 1,
			"agent_roster": {"connections": [
				{"id":"guardian","launcher":{"kind":"executable","command":"legacy-agent"}}
			]}
		}`},
		{name: "invalid sandbox and ambiguous credential", expectRestrictedSave: true, raw: `{
			"schema_version": 1,
			"sandbox": "unusable",
			"models": {"configs": [
				{"provider":"openai","model":"gpt-5","credential_ref":"apikey:test:shared","token":"legacy-first"},
				{"provider":"openai","model":"gpt-5","credential_ref":"apikey:test:shared","token":"legacy-second"}
			]}
		}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			path := filepath.Join(root, "config.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			stack, err := newGatewayAppTestStack(t, Config{StoreDir: root, WorkspaceCWD: t.TempDir()})
			if err != nil {
				t.Fatalf("start Host: %v", err)
			}
			if err := stack.WaitApprovalRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if got := readConfigFileForTest(t, root); got != tc.raw {
				t.Fatal("Host startup changed the legacy source")
			}
			status := stack.ControlStatus()
			revision, err := status.ConfigurationRevision(ctx)
			if err != nil || revision != 0 {
				t.Fatalf("initial revision = %d, %v", revision, err)
			}
			result, err := stack.ConfigurationCommands().ConnectModel(ctx, appserver.Principal{ID: stack.UserID()}, appserver.ConnectModelRequest{
				WriteBase: appserver.WriteBase{OperationID: "configure-current-model", ExpectedRevision: &revision},
				Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "configured", BaseURL: "https://provider.invalid/v1", APIKey: "fixture"},
			})
			if err != nil || result.Outcome != appserver.OutcomeCommitted {
				t.Fatalf("ConnectModel = %#v, %v", result, err)
			}
			doc, err := LoadAppConfig(root)
			if err != nil || doc.ConfigurationRevision != 1 || len(doc.Models.Configs) != 1 || doc.Models.Configs[0].Model != "configured" {
				t.Fatalf("current config revision/models = %d/%d, %v", doc.ConfigurationRevision, len(doc.Models.Configs), err)
			}
			if tc.expectRestrictedSave && (doc.Sandbox.RequestedType != "auto" || configstore.SandboxNetworkEnabled(doc.Sandbox) || doc.Runtime.ApprovalMode != "manual") {
				t.Fatalf("model connection changed legacy recovery restrictions: %#v, %#v", doc.Sandbox, doc.Runtime)
			}
			if backup, err := os.ReadFile(path + ".v1.bak"); err != nil || string(backup) != tc.raw {
				t.Fatalf("current save did not preserve the original config: %v", err)
			}
		})
	}
}

func readConfigFileForTest(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatalf("ReadFile(config.json) error = %v", err)
	}
	return string(data)
}

func TestAppConfigStoreCanPersistPlugins(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := configstore.New(root)
	_, err := store.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{
				ID:          "superpowers",
				Name:        "Superpowers",
				Root:        "/some/root/superpowers",
				Manifest:    "/some/root/superpowers/.caelis-plugin/plugin.json",
				Kind:        "caelis",
				Enabled:     true,
				Version:     "5.1.0",
				Description: "A great plugin",
				Managed:     true,
				CacheRoot:   "/some/root",
			},
		},
	})
	if err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}

	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if len(doc.Plugins) != 1 {
		t.Fatalf("len(doc.Plugins) = %d, want 1", len(doc.Plugins))
	}
	p := doc.Plugins[0]
	if p.ID != "superpowers" || p.Name != "Superpowers" || p.Root != "/some/root/superpowers" || p.Kind != "caelis" || !p.Enabled || !p.Managed || p.CacheRoot != "/some/root" {
		t.Errorf("unexpected plugin persisted contents: %+v", p)
	}
}

func TestAppConfigStoreCanPersistMCPServers(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store := configstore.New(root)
	_, err := store.CompareAndSave(t.Context(), AppConfig{
		MCPServers: mcpconfig.Servers{
			"context7": {
				Command: "npx",
				Args:    []string{"-y", "@upstash/context7-mcp"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}

	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	server, ok := doc.MCPServers["context7"]
	if !ok || server.Command != "npx" || len(server.Args) != 2 || server.Args[1] != "@upstash/context7-mcp" {
		t.Fatalf("MCPServers = %#v, want persisted context7 catalog", doc.MCPServers)
	}
}

func TestAppConfigStorePersistsWorkspaceTrustDecision(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	store := configstore.New(root)
	if _, err := store.CompareAndSave(t.Context(), AppConfig{WorkspaceTrust: workspacetrust.Configuration{
		workspace: workspacetrust.Untrusted,
	}}); err != nil {
		t.Fatalf("CompareAndSave() error = %v", err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := workspacetrust.Lookup(doc.WorkspaceTrust, workspace); got != workspacetrust.Untrusted {
		t.Fatalf("workspace trust = %q, want %q", got, workspacetrust.Untrusted)
	}
}

func checkConcurrentConfigWriters(t *testing.T, root string, expected uint64, mutate func(*Stack, string) (uint64, error)) {
	t.Helper()
	type outcome struct {
		revision uint64
		err      error
	}
	sessions := sessionmemory.NewStore(sessionmemory.Config{})
	start := make(chan struct{})
	results := make(chan outcome, 2)
	var writes atomic.Int32
	for _, name := range []string{"first", "second"} {
		store := configstore.New(root)
		store.WriteOps.SyncFile = func(file *os.File) error {
			writes.Add(1)
			return file.Sync()
		}
		stack := &Stack{composition: runtimeComposition{authorities: runtimeHostAuthorities{store: store}, sessions: sessions}}
		testControlCommandBackend(stack)
		go func() {
			<-start
			revision, err := mutate(stack, name)
			results <- outcome{revision, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, configstore.ErrConfigurationRevisionConflict) ||
		first.revision != expected+1 || second.revision != expected+1 || writes.Load() != 1 {
		t.Fatalf("writers = %+v, %+v, writes = %d, want commit and conflict at revision %d", first, second, writes.Load(), expected+1)
	}
}

// Inject faults at the filesystem boundary so revision checks, serialization,
// replacement and committed-write classification all use the production path.
func installCommittedConfigSaveFault(t *testing.T, stack *Stack, stage string, fault error) func() int {
	t.Helper()
	store := stack.composition.authorities.store
	writes := 0
	switch stage {
	case "chmod":
		store.WriteOps.Chmod = func(path string, mode os.FileMode) error {
			if path != store.Path() {
				return os.Chmod(path, mode)
			}
			writes++
			return fault
		}
	case "fsync":
		store.WriteOps.FsyncDir = func(string) error {
			writes++
			return fault
		}
	default:
		t.Fatalf("unknown committed fault stage %q", stage)
	}
	return func() int { return writes }
}

func blockReadAfterCommit(t *testing.T, store *configstore.Store) func() {
	t.Helper()
	var restore func()
	after := store.AfterSave
	store.AfterSave = func() {
		if after != nil {
			after()
		}
		restore = blockConfigRead(t, store)
	}
	return func() {
		t.Helper()
		if restore == nil {
			t.Fatal("configuration was never committed")
		}
		restore()
	}
}

func blockConfigRead(t *testing.T, store *configstore.Store) func() {
	t.Helper()
	path := store.Path()
	backup := path + ".unavailable"
	err := os.Rename(path, backup)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	restore := sync.OnceFunc(func() {
		if removeErr := os.Remove(path); removeErr != nil {
			t.Fatal(removeErr)
		}
		if err == nil {
			if restoreErr := os.Rename(backup, path); restoreErr != nil {
				t.Fatal(restoreErr)
			}
		}
	})
	t.Cleanup(restore)
	return restore
}
