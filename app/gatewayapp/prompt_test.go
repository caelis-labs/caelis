package gatewayapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
)

func TestNewLocalStackLoadsPluginSkills(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "caelis_store")
	workspaceDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		t.Fatalf("mkdir storeDir: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0700); err != nil {
		t.Fatalf("mkdir workspaceDir: %v", err)
	}

	// Create a plugin directory
	pluginRoot := filepath.Join(tmp, "my-plugin")
	skillsDir := filepath.Join(pluginRoot, "skills", "plugin-skill")
	if err := os.MkdirAll(skillsDir, 0700); err != nil {
		t.Fatalf("mkdir plugin skills: %v", err)
	}
	// Write native Caelis plugin manifest.
	metaDir := filepath.Join(pluginRoot, ".caelis-plugin")
	if err := os.MkdirAll(metaDir, 0700); err != nil {
		t.Fatalf("mkdir plugin metadata: %v", err)
	}
	manifest := `{
		"name": "my-plugin",
		"version": "1.0.0",
		"description": "A test plugin with skills"
	}`
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	// Write SKILL.md
	skillMD := "---\nname: plugin-skill\ndescription: Plugin skill description.\n---\n# Plugin Skill\nBody."
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte(skillMD), 0600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	// Prepare config store and write AppConfig with the plugin enabled
	configStore := configstore.New(storeDir)
	_, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{
				ID:      "my-plugin",
				Root:    pluginRoot,
				Enabled: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	// Create stack configuration
	cfg := Config{
		AppName:      "CAELIS",
		StoreDir:     storeDir,
		WorkspaceCWD: workspaceDir,
		SkillDirs:    []string{t.TempDir()},
		Sandbox:      SandboxConfig{RequestedType: "host"},
	}

	stack, err := newGatewayAppTestStack(t, cfg)
	if err != nil {
		t.Fatalf("NewLocalStack() error = %v", err)
	}
	defer stack.Close()

	systemPrompt := stack.composition.activeRuntime.ResolvedPrompt
	if !strings.Contains(systemPrompt, "my-plugin:plugin-skill") {
		t.Fatalf("expected system prompt to contain plugin skill, but it didn't.\nPrompt:\n%s", systemPrompt)
	}
	if !strings.Contains(systemPrompt, `<sandbox_policy>{"route":"host","permission":"danger_full_access","network":"inherit"`) {
		t.Fatalf("system prompt missing effective Host Runtime policy:\n%s", systemPrompt)
	}
}

func TestNewLocalStackIsolatesMalformedPlugin(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "caelis_store")
	workspaceDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		t.Fatalf("mkdir storeDir: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0700); err != nil {
		t.Fatalf("mkdir workspaceDir: %v", err)
	}

	// Create a plugin directory but write an invalid JSON manifest
	pluginRoot := filepath.Join(tmp, "malformed-plugin")
	if err := os.MkdirAll(pluginRoot, 0700); err != nil {
		t.Fatalf("mkdir plugin root: %v", err)
	}
	metaDir := filepath.Join(pluginRoot, ".caelis-plugin")
	if err := os.MkdirAll(metaDir, 0700); err != nil {
		t.Fatalf("mkdir plugin metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte("invalid-json{"), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	healthyRoot := filepath.Join(tmp, "healthy-plugin")
	healthyMeta := filepath.Join(healthyRoot, ".caelis-plugin")
	if err := os.MkdirAll(healthyMeta, 0700); err != nil {
		t.Fatalf("mkdir healthy metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(healthyMeta, "plugin.json"), []byte(`{"name":"healthy-plugin"}`), 0600); err != nil {
		t.Fatalf("write healthy manifest: %v", err)
	}
	healthySkill := filepath.Join(healthyRoot, "skills", "healthy-skill")
	if err := os.MkdirAll(healthySkill, 0700); err != nil {
		t.Fatalf("mkdir healthy skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(healthySkill, "SKILL.md"), []byte("---\nname: healthy-skill\ndescription: Healthy plugin skill.\n---\n# Healthy\n"), 0600); err != nil {
		t.Fatalf("write healthy skill: %v", err)
	}

	// Prepare config store and write AppConfig with the plugin enabled
	configStore := configstore.New(storeDir)
	_, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{
				ID:      "malformed-plugin",
				Root:    pluginRoot,
				Enabled: true,
			},
			{ID: "healthy-plugin", Root: healthyRoot, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	// Create stack configuration
	cfg := Config{
		AppName:      "CAELIS",
		StoreDir:     storeDir,
		WorkspaceCWD: workspaceDir,
		SkillDirs:    []string{t.TempDir()},
		Sandbox:      SandboxConfig{RequestedType: "host"},
	}

	stack, err := newGatewayAppTestStack(t, cfg)
	if err != nil {
		t.Fatalf("Host startup with malformed plugin: %v", err)
	}
	defer stack.Close()
	plugins, err := stack.ControlPluginReads().List(context.Background())
	if err != nil || len(plugins) != 2 {
		t.Fatalf("Plugin list = %+v, %v", plugins, err)
	}
	for _, info := range plugins {
		if info.ID == "malformed-plugin" && (info.Status == "active" || info.Warning == "") {
			t.Fatalf("malformed Plugin was not isolated: %+v", info)
		}
		if info.ID == "healthy-plugin" && (info.Status != "active" || len(info.Skills) != 1 || info.Skills[0] != "healthy-plugin:healthy-skill") {
			t.Fatalf("healthy Plugin unavailable: %+v", info)
		}
	}
	systemPrompt := stack.composition.activeRuntime.ResolvedPrompt
	if !strings.Contains(systemPrompt, "healthy-plugin:healthy-skill") || strings.Contains(systemPrompt, "malformed-plugin:") {
		t.Fatalf("Runtime prompt contains wrong Plugin Skills:\n%s", systemPrompt)
	}
}
