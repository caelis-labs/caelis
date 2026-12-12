package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	pluginapi "github.com/caelis-labs/caelis/control/plugin"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	kernelimpl "github.com/caelis-labs/caelis/internal/kernel"
)

// helpers shared across plugin service tests

func buildMinimalPluginDir(t *testing.T, root string, manifestJSON string) {
	t.Helper()
	manifestDir := filepath.Join(root, ".caelis-plugin")
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatalf("mkdir plugin manifest dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), []byte(manifestJSON), 0o600); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
}

func buildPluginStack(t *testing.T, storeDir, workspaceDir string) *Stack {
	t.Helper()
	// Full Stack construction opens SQLite and durable file stores. Callers
	// intentionally remain serial so host fsync contention does not dominate
	// otherwise independent plugin assertions.
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	cfg := Config{
		AppName:      "CAELIS",
		StoreDir:     storeDir,
		WorkspaceCWD: workspaceDir,
		SkillDirs:    []string{t.TempDir()},
		Sandbox:      SandboxConfig{RequestedType: "host"},
	}
	stack, err := newTestLocalStack(cfg)
	if err != nil {
		t.Fatalf("NewLocalStack() error = %v", err)
	}
	t.Cleanup(func() { _ = stack.Close() })
	return stack
}

// TestPluginServiceAddPathHappyPath verifies that AddPath registers the plugin
// and persists the config so List and Inspect see it.
func TestPluginServiceAddPathHappyPath(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	pluginDir := filepath.Join(tmp, "myplugin")
	buildMinimalPluginDir(t, pluginDir, `{"name":"my-plugin","version":"1.2.3","description":"A test plugin"}`)

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	info, err := stack.plugins().AddPath(ctx, pluginDir)
	if err != nil {
		t.Fatalf("AddPath() error = %v", err)
	}
	if info.ID != "myplugin" {
		t.Errorf("AddPath() ID = %q, want %q", info.ID, "myplugin")
	}
	if !info.Enabled {
		t.Error("AddPath() Enabled = false, want true")
	}
	if info.Status != "active" {
		t.Errorf("AddPath() Status = %q, want %q", info.Status, "active")
	}

	// Verify persistence: reload via List
	plugins, err := stack.plugins().List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(plugins) != 1 {
		t.Fatalf("List() len = %d, want 1", len(plugins))
	}
	if plugins[0].ID != "myplugin" {
		t.Errorf("List()[0].ID = %q, want %q", plugins[0].ID, "myplugin")
	}
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatalf("Load config after AddPath: %v", err)
	}
	if len(doc.Plugins) != 1 || doc.Plugins[0].Manifest == "" || doc.Plugins[0].Kind != "caelis" {
		t.Fatalf("persisted plugin manifest metadata = %+v, want caelis manifest metadata", doc.Plugins)
	}

	// Verify Inspect
	detail, err := stack.plugins().Inspect(ctx, "myplugin")
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if detail.Name != "my-plugin" {
		t.Errorf("Inspect().Name = %q, want %q", detail.Name, "my-plugin")
	}
	if detail.Version != "1.2.3" {
		t.Errorf("Inspect().Version = %q, want %q", detail.Version, "1.2.3")
	}
}

func TestDetachedRuntimePluginsRejectMutations(t *testing.T) {
	stack := buildPluginStack(t, t.TempDir(), t.TempDir())
	ctx := context.Background()
	before, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}

	activated := activateFutureAssemblyRuntime(t, stack, "detached-plugin-write")
	if _, err := activated.Plugins().Enable(ctx, "missing"); !errors.Is(err, pluginapi.ErrHostUnavailable) {
		t.Fatalf("detached Plugins().Enable() error = %v, want ErrHostUnavailable", err)
	}
	if _, err := activated.pluginReads().List(ctx); err != nil {
		t.Fatalf("detached pluginReads().List() error = %v", err)
	}
	after, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if after.ConfigurationRevision != before.ConfigurationRevision {
		t.Fatalf("Host configuration revision = %d, want unchanged %d", after.ConfigurationRevision, before.ConfigurationRevision)
	}
}

// TestPluginServiceEnableDisableHappyPath exercises Enable→Disable lifecycle.
func TestPluginServiceEnableDisableHappyPath(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	pluginDir := filepath.Join(tmp, "myplugin")
	buildMinimalPluginDir(t, pluginDir, `{"name":"my-plugin","version":"1.0.0","description":"A test plugin"}`)

	// Pre-seed config with plugin disabled
	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{{ID: "myplugin", Root: pluginDir, Enabled: false}},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	// Enable
	info, err := stack.plugins().Enable(ctx, "myplugin")
	if err != nil {
		t.Fatalf("Enable() error = %v", err)
	}
	if !info.Enabled {
		t.Error("Enable() Enabled = false, want true")
	}
	if info.Status != "active" {
		t.Errorf("Enable() Status = %q, want %q", info.Status, "active")
	}

	// Verify List shows active
	plugins, err := stack.plugins().List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(plugins) != 1 || !plugins[0].Enabled {
		t.Errorf("List() after Enable: enabled = %v, want true", plugins[0].Enabled)
	}

	// Disable
	dinfo, err := stack.plugins().Disable(ctx, "myplugin")
	if err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	if dinfo.Enabled {
		t.Error("Disable() Enabled = true, want false")
	}
	if dinfo.Status != "inactive" {
		t.Errorf("Disable() Status = %q, want %q", dinfo.Status, "inactive")
	}

	// Verify List shows inactive
	plugins, err = stack.plugins().List(ctx)
	if err != nil {
		t.Fatalf("List() after Disable error = %v", err)
	}
	if len(plugins) != 1 || plugins[0].Enabled {
		t.Errorf("List() after Disable: enabled = %v, want false", plugins[0].Enabled)
	}
}

func TestPluginServiceAddPathAffectsFutureSessionSkillPrompt(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	pluginDir := filepath.Join(tmp, "skillplugin")
	skillDir := filepath.Join(pluginDir, "skills", "runtime-skill")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	buildMinimalPluginDir(t, pluginDir, `{"name":"skill-plugin","version":"1.0.0"}`)
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: runtime-skill\ndescription: Runtime plugin skill.\n---\n# Runtime Skill\n"), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	systemPrompt := stack.composition.activeRuntime.ResolvedPrompt
	if strings.Contains(systemPrompt, "runtime-skill") {
		t.Fatalf("runtime-skill unexpectedly present before plugin add:\n%s", systemPrompt)
	}

	if _, err := stack.plugins().AddPath(ctx, pluginDir); err != nil {
		t.Fatalf("AddPath() error = %v", err)
	}
	activated := activateFutureAssemblyRuntime(t, stack, "plugin-skill-enabled")
	systemPrompt = activated.activeRuntime.ResolvedPrompt
	if !strings.Contains(systemPrompt, "skillplugin:runtime-skill") {
		t.Fatalf("runtime-skill missing from future Session activation:\n%s", systemPrompt)
	}

	if _, err := stack.plugins().Disable(ctx, "skillplugin"); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	if current := activated.activeRuntime.ResolvedPrompt; !strings.Contains(current, "skillplugin:runtime-skill") {
		t.Fatalf("active Session lost its fixed plugin skill:\n%s", current)
	}
	disabled := activateFutureAssemblyRuntime(t, stack, "plugin-skill-disabled")
	systemPrompt = disabled.activeRuntime.ResolvedPrompt
	if strings.Contains(systemPrompt, "runtime-skill") {
		t.Fatalf("runtime-skill present in activation after plugin disable:\n%s", systemPrompt)
	}
}

// TestPluginServiceRemoveHappyPath verifies that Remove deletes the entry.
func TestPluginServiceRemoveHappyPath(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	pluginDir := filepath.Join(tmp, "myplugin")
	buildMinimalPluginDir(t, pluginDir, `{"name":"my-plugin","version":"1.0.0","description":""}`)

	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{{ID: "myplugin", Root: pluginDir, Enabled: false}},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	if err := stack.plugins().Remove(ctx, "myplugin"); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}

	// List should now be empty
	plugins, err := stack.plugins().List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(plugins) != 0 {
		t.Errorf("List() after Remove: len = %d, want 0", len(plugins))
	}

	// Inspect should return not-found
	_, err = stack.plugins().Inspect(ctx, "myplugin")
	if err == nil || !strings.Contains(err.Error(), "plugin not found") {
		t.Errorf("Inspect() after Remove: err = %v, want 'plugin not found'", err)
	}
}

// TestPluginServiceEnableValidatesBeforeCAS verifies that a missing enabled
// plugin is rejected before configuration is committed.
func TestPluginServiceEnableValidatesBeforeCAS(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	pluginDir := filepath.Join(tmp, "brokenplug")
	buildMinimalPluginDir(t, pluginDir, `{"name":"broken-plug","version":"0.1.0"}`)

	// Seed config with plugin disabled
	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{{ID: "brokenplug", Root: pluginDir, Enabled: false}},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	// Sabotage the plugin directory so candidate validation fails before CAS.
	if err := os.RemoveAll(pluginDir); err != nil {
		t.Fatalf("remove plugin dir: %v", err)
	}

	// Enable should fail because rebuild cannot parse the missing directory.
	_, err := stack.plugins().Enable(ctx, "brokenplug")
	if err == nil {
		t.Fatal("Enable() with missing plugin dir: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "parse enabled plugin") {
		t.Errorf("Enable() error = %q, want candidate validation failure", err.Error())
	}

	// Config should have been rolled back: plugin still disabled.
	doc, loadErr := configStore.Load()
	if loadErr != nil {
		t.Fatalf("configStore.Load() error = %v", loadErr)
	}
	if len(doc.Plugins) != 1 {
		t.Fatalf("after rollback: plugin count = %d, want 1", len(doc.Plugins))
	}
	if doc.Plugins[0].Enabled {
		t.Error("after rollback: plugin is enabled, want disabled (rollback failed)")
	}
}

func TestPluginServiceRemoveRejectsInvalidCandidateBeforeCAS(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	goodDir := filepath.Join(tmp, "goodplugin")
	badDir := filepath.Join(tmp, "badplugin")
	buildMinimalPluginDir(t, goodDir, `{"name":"good","version":"1.0.0"}`)
	buildMinimalPluginDir(t, badDir, `{"name":"bad","version":"1.0.0"}`)

	// Both enabled initially
	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{ID: "goodplugin", Root: goodDir, Enabled: true},
			{ID: "badplugin", Root: badDir, Enabled: true},
		},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	// Sabotage badplugin by removing its directory. Since it is enabled,
	// any future rebuild will fail to parse it.
	if err := os.RemoveAll(badDir); err != nil {
		t.Fatalf("remove baddir: %v", err)
	}

	// Remove goodplugin — this should fail during rebuild because badplugin is broken
	err := stack.plugins().Remove(ctx, "goodplugin")
	if err == nil {
		t.Fatal("Remove(goodplugin) expected error, got nil")
	}
	if !strings.Contains(err.Error(), "parse enabled plugin") {
		t.Errorf("unexpected error: %v", err)
	}

	// Verify rollback: goodplugin should still be in the config (and badplugin too)
	doc, loadErr := configStore.Load()
	if loadErr != nil {
		t.Fatalf("configStore.Load() error = %v", loadErr)
	}
	var foundGood, foundBad bool
	for _, p := range doc.Plugins {
		if p.ID == "goodplugin" {
			foundGood = true
		}
		if p.ID == "badplugin" {
			foundBad = true
		}
	}
	if !foundGood {
		t.Error("goodplugin was deleted from config, rollback failed")
	}
	if !foundBad {
		t.Error("badplugin was deleted from config, rollback failed")
	}
}

// TestPluginServiceListSkipsParseForDisabled verifies that disabled plugins
// do not trigger a parse error in List output.
func TestPluginServiceListSkipsParseForDisabled(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	// Disabled plugin with a missing root directory.
	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{ID: "ghost", Root: filepath.Join(tmp, "nonexistent"), Enabled: false, Name: "Ghost Plugin"},
		},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	plugins, err := stack.plugins().List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v (disabled plugin with bad path should not fail list)", err)
	}
	if len(plugins) != 1 {
		t.Fatalf("List() len = %d, want 1", len(plugins))
	}
	p := plugins[0]
	if p.ID != "ghost" {
		t.Errorf("List()[0].ID = %q, want %q", p.ID, "ghost")
	}
	// Status must be inactive, not error (we skip deep parse for disabled).
	if p.Status != "inactive" {
		t.Errorf("List()[0].Status = %q, want %q", p.Status, "inactive")
	}
	// Warning should be empty (no parse was attempted).
	if p.Warning != "" {
		t.Errorf("List()[0].Warning = %q, want empty", p.Warning)
	}
}

// TestPluginServiceNotFoundErrors verifies consistent "not found" errors.
func TestPluginServiceNotFoundErrors(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"Enable", func() error { _, err := stack.plugins().Enable(ctx, "nosuch"); return err }},
		{"Disable", func() error { _, err := stack.plugins().Disable(ctx, "nosuch"); return err }},
		{"Remove", func() error { return stack.plugins().Remove(ctx, "nosuch") }},
		{"Inspect", func() error { _, err := stack.plugins().Inspect(ctx, "nosuch"); return err }},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.fn()
			if err == nil {
				t.Fatalf("%s() with unknown id: expected error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "plugin not found") {
				t.Errorf("%s() error = %q, want 'plugin not found'", tc.name, err.Error())
			}
		})
	}
}

// TestPluginServiceAddPathRejectsNonDirectory verifies AddPath rejects files.
func TestPluginServiceAddPathRejectsNonDirectory(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	aFile := filepath.Join(tmp, "notadir.txt")
	if err := os.WriteFile(aFile, []byte("hi"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	_, err := stack.plugins().AddPath(context.Background(), aFile)
	if err == nil {
		t.Fatal("AddPath() with file path: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("AddPath() error = %q, want 'not a directory'", err.Error())
	}
}

func TestPluginServiceDisableRejectsInvalidCandidateBeforeCAS(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	goodDir := filepath.Join(tmp, "goodplugin")
	badDir := filepath.Join(tmp, "badplugin")
	buildMinimalPluginDir(t, goodDir, `{"name":"good","version":"1.0.0"}`)
	buildMinimalPluginDir(t, badDir, `{"name":"bad","version":"1.0.0"}`)

	// Both enabled initially
	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{ID: "goodplugin", Root: goodDir, Enabled: true},
			{ID: "badplugin", Root: badDir, Enabled: true},
		},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	// Sabotage badplugin
	if err := os.RemoveAll(badDir); err != nil {
		t.Fatalf("remove baddir: %v", err)
	}

	// Disable goodplugin — this should fail during rebuild because badplugin is broken
	_, err := stack.plugins().Disable(ctx, "goodplugin")
	if err == nil {
		t.Fatal("Disable(goodplugin) expected error, got nil")
	}
	if !strings.Contains(err.Error(), "parse enabled plugin") {
		t.Errorf("unexpected error: %v", err)
	}

	// Verify rollback: goodplugin should still be enabled in the config
	doc, loadErr := configStore.Load()
	if loadErr != nil {
		t.Fatalf("configStore.Load() error = %v", loadErr)
	}
	for _, p := range doc.Plugins {
		if p.ID == "goodplugin" && !p.Enabled {
			t.Error("goodplugin was disabled in config, rollback failed")
		}
	}
}

func TestPluginServiceCommitsWhileTurnIsActiveWithoutReplacingRuntime(t *testing.T) {
	ctx := context.Background()
	stack, activeSession := newLocalStateTestStack(t)

	blocking := &blockingRuntime{session: activeSession, release: make(chan struct{})}
	gw, err := kernelimpl.New(kernelimpl.Config{
		Sessions: stack.composition.sessions,
		Runtime:  blocking,
		Resolver: blockingResolver{},
	})
	if err != nil {
		t.Fatalf("kernel.New() error = %v", err)
	}
	stack.composition.gateway = gw

	handle, err := stack.composition.currentGateway().BeginTurn(ctx, kernelimpl.BeginTurnRequest{
		SessionRef: activeSession.SessionRef,
		Input:      "hold active",
	})
	if err != nil {
		t.Fatalf("BeginTurn() error = %v", err)
	}
	defer handle.Handle.Close()
	defer func() {
		close(blocking.release)
		if err := handle.Handle.WaitCompletion(t.Context()); err != nil {
			t.Error(err)
		}
	}()

	if got := len(stack.composition.currentGateway().ActiveTurns()); got != 1 {
		t.Fatalf("ActiveTurns() len = %d, want 1", got)
	}
	activeGateway := stack.composition.currentGateway()

	existingDir := filepath.Join(t.TempDir(), "some-plugin")
	buildMinimalPluginDir(t, existingDir, `{"name":"existing","version":"1.0.0"}`)
	_, err = stack.plugins().AddPath(ctx, existingDir)
	if err != nil {
		t.Errorf("AddPath() error = %v", err)
	}

	_, err = stack.plugins().Disable(ctx, "some-plugin")
	if err != nil {
		t.Errorf("Disable() error = %v", err)
	}

	_, err = stack.plugins().Enable(ctx, "some-plugin")
	if err != nil {
		t.Errorf("Enable() error = %v", err)
	}

	err = stack.plugins().Remove(ctx, "some-plugin")
	if err != nil {
		t.Errorf("Remove() error = %v", err)
	}
	if stack.composition.currentGateway() != activeGateway {
		t.Fatal("Plugin configuration replaced the active Runtime")
	}
}

func TestPluginServiceValidationFailureDoesNotEnterConfigWriter(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	goodDir := filepath.Join(tmp, "goodplugin")
	buildMinimalPluginDir(t, goodDir, `{"name":"good","version":"1.0.0"}`)

	configStore := configstore.New(storeDir)
	if _, err := configStore.CompareAndSave(t.Context(), AppConfig{
		Plugins: []PluginConfig{
			{ID: "goodplugin", Root: goodDir, Enabled: false},
		},
	}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	// Sabotage goodDir directory so Enable will fail during rebuild
	if err := os.RemoveAll(goodDir); err != nil {
		t.Fatalf("remove goodDir: %v", err)
	}

	var saveCount int
	stack.composition.authorities.store.WriteOps.CreateTemp = func(dir, pattern string) (*os.File, error) {
		saveCount++
		return os.CreateTemp(dir, pattern)
	}

	_, err := stack.plugins().Enable(ctx, "goodplugin")
	if err == nil {
		t.Fatal("Enable() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "parse enabled plugin") {
		t.Errorf("expected candidate validation failure, got: %v", err)
	}
	if saveCount != 0 {
		t.Errorf("validation failure entered config writer %d times", saveCount)
	}
}

func pluginServiceMCPHandler() http.Handler {
	type args struct {
		Name string `json:"name"`
	}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "caelis-plugin-e2e", Version: "1.0.0"}, nil)
	mcpsdk.AddTool[args, any](server, &mcpsdk.Tool{
		Name:        "read_e2e_fixture",
		Description: "Reads the plugin E2E fixture.",
	}, func(_ context.Context, _ *mcpsdk.CallToolRequest, input args) (*mcpsdk.CallToolResult, any, error) {
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "receipt:" + input.Name}},
		}, nil, nil
	})
	return mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, &mcpsdk.StreamableHTTPOptions{Stateless: true})
}

func TestPluginServiceMCPServers(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(storeDir, 0o700)
	_ = os.MkdirAll(workspaceDir, 0o700)

	endpoint := httptest.NewServer(pluginServiceMCPHandler())
	t.Cleanup(endpoint.Close)
	manifestJSON := fmt.Sprintf(`{"name":"mcp-plugin","version":"1.0.0","mcpServers":{"myserver":{"url":%q}}}`, endpoint.URL)

	pluginDir := filepath.Join(tmp, "myplugin")
	buildMinimalPluginDir(t, pluginDir, manifestJSON)

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	info, err := stack.plugins().AddPath(ctx, pluginDir)
	if err != nil {
		t.Fatalf("AddPath() failed: %v", err)
	}

	if len(info.MCPServers) != 1 {
		t.Fatalf("expected 1 MCP server, got %d", len(info.MCPServers))
	}
	mcpSrv := info.MCPServers[0]
	if mcpSrv.Name != "myserver" {
		t.Errorf("expected server name 'myserver', got %s", mcpSrv.Name)
	}
	if mcpSrv.Status != "stopped" {
		t.Errorf("expected current Host status 'stopped', got %s", mcpSrv.Status)
	}
	if len(mcpSrv.Tools) != 0 {
		t.Errorf("expected no current Host tools, got %v", mcpSrv.Tools)
	}

	activated := activateFutureAssemblyRuntime(t, stack, "plugin-mcp-enabled")
	select {
	case <-activated.mcpMgr.Initialized():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	detail, err := activated.pluginReads().Inspect(ctx, "myplugin")
	if err != nil {
		t.Fatalf("Inspect() failed: %v", err)
	}
	if len(detail.MCPServers) != 1 || detail.MCPServers[0].Status != "running" {
		t.Errorf("expected running MCP server in inspect, got: %+v", detail.MCPServers)
	}
	const name = "myserver__read_e2e_fixture"
	item, ok, err := activated.mcpMgr.Lookup(ctx, name)
	if err != nil || !ok {
		t.Fatalf("lookup %s = %t, %v", name, ok, err)
	}
	result, err := item.Call(ctx, tool.Call{ID: "read-fixture", Name: name, Input: []byte(`{"name":"sample"}`)})
	if err != nil || len(result.Content) != 1 || result.Content[0] != tool.Text("receipt:sample") {
		t.Fatalf("plugin MCP receipt = %+v, %v", result, err)
	}
	if err := stack.plugins().Remove(ctx, "myplugin"); err != nil {
		t.Fatalf("Remove() failed: %v", err)
	}
	pinned, err := activated.pluginReads().Inspect(ctx, "myplugin")
	if err != nil {
		t.Fatalf("active Runtime pinned Inspect() failed: %v", err)
	}
	if !pinned.Enabled || len(pinned.MCPServers) != 1 || pinned.MCPServers[0].Status != "running" {
		t.Fatalf("active Runtime Plugin view = %#v, want enabled pinned MCP", pinned)
	}
	future := activateFutureAssemblyRuntime(t, stack, "plugin-mcp-removed")
	if _, err := future.pluginReads().Inspect(ctx, "myplugin"); err == nil {
		t.Fatal("future Runtime Inspect() error = nil after Host removal")
	}
	if _, err := os.Stat(filepath.Join(storeDir, "builtin-plugins")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("optional plugin lifecycle touched the built-in package cache: %v", err)
	}
}

func TestPluginServiceAgentContributions(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(storeDir, 0o700)
	_ = os.MkdirAll(workspaceDir, 0o700)

	pluginDir := filepath.Join(tmp, "agentplugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".caelis-plugin"), 0o700); err != nil {
		t.Fatalf("mkdir caelis manifest dir: %v", err)
	}
	manifestJSON := fmt.Sprintf(`{
		"name": "agent-plugin",
		"version": "1.0.0",
		"agents": [
			{
				"name": "plugin-helper",
				"description": "Plugin helper agent",
				"command": %q,
				"args": ["-test.run=^$"],
				"env": {"PLUGIN_AGENT_TEST": "1"}
			}
		]
	}`, os.Args[0])
	if err := os.WriteFile(filepath.Join(pluginDir, ".caelis-plugin", "plugin.json"), []byte(manifestJSON), 0o600); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}

	stack := buildPluginStack(t, storeDir, workspaceDir)
	ctx := context.Background()

	info, err := stack.plugins().AddPath(ctx, pluginDir)
	if err != nil {
		t.Fatalf("AddPath() failed: %v", err)
	}
	if len(info.Agents) != 1 || info.Agents[0] != "plugin-helper" {
		t.Fatalf("AddPath() agents = %#v, want plugin-helper", info.Agents)
	}

	activated := activateFutureAssemblyRuntime(t, stack, "plugin-agent-enabled")
	agent, ok := agentConfigByNameForPluginTest(activated.activeRuntime.Assembly.Agents, "plugin-helper")
	if !ok {
		t.Fatalf("plugin-helper missing from future Session assembly: %#v", activated.activeRuntime.Assembly.Agents)
	}
	if agent.Command != os.Args[0] {
		t.Fatalf("plugin-helper command = %q, want %q", agent.Command, os.Args[0])
	}
	if got := agent.Env["PLUGIN_AGENT_TEST"]; got != "1" {
		t.Fatalf("plugin-helper env PLUGIN_AGENT_TEST = %q, want 1", got)
	}
	if agent.WorkDir != pluginDir {
		t.Fatalf("plugin-helper workdir = %q, want plugin dir %q", agent.WorkDir, pluginDir)
	}

	detail, err := stack.plugins().Inspect(ctx, "agentplugin")
	if err != nil {
		t.Fatalf("Inspect() failed: %v", err)
	}
	if len(detail.Agents) != 1 || detail.Agents[0] != "plugin-helper" {
		t.Fatalf("Inspect() agents = %#v, want plugin-helper", detail.Agents)
	}

	if _, err := stack.plugins().Disable(ctx, "agentplugin"); err != nil {
		t.Fatalf("Disable() failed: %v", err)
	}
	if _, ok := agentConfigByNameForPluginTest(stack.composition.activeRuntime.Assembly.Agents, "plugin-helper"); ok {
		t.Fatalf("plugin-helper still present after disable: %#v", stack.composition.activeRuntime.Assembly.Agents)
	}
}

func TestPluginServiceRejectsAgentCollisionBeforeCAS(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")
	workspaceDir := filepath.Join(tmp, "ws")
	pluginDir := filepath.Join(tmp, "agentplugin")
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	manifestJSON := fmt.Sprintf(`{
		"name": "agent-plugin",
		"version": "1.0.0",
		"agents": [{"name": "shared-helper", "command": %q}]
	}`, os.Args[0])
	buildMinimalPluginDir(t, pluginDir, manifestJSON)

	stack, err := newTestLocalStack(Config{
		AppName:      "CAELIS",
		StoreDir:     storeDir,
		WorkspaceCWD: workspaceDir,
		SkillDirs:    []string{t.TempDir()},
		Sandbox:      SandboxConfig{RequestedType: "host"},
		Assembly: assembly.ResolvedAssembly{Agents: []assembly.AgentConfig{{
			Name: "shared-helper", Command: os.Args[0],
		}}},
	})
	if err != nil {
		t.Fatalf("NewLocalStack() error = %v", err)
	}
	t.Cleanup(func() { _ = stack.Close() })

	if _, err := stack.plugins().AddPath(context.Background(), pluginDir); err == nil || !strings.Contains(err.Error(), "conflicts with an existing Agent") {
		t.Fatalf("AddPath(colliding Agent) error = %v, want pre-CAS collision rejection", err)
	}
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Plugins) != 0 {
		t.Fatalf("plugins after rejected candidate = %#v, want unchanged configuration", doc.Plugins)
	}
}

func agentConfigByNameForPluginTest(agents []assembly.AgentConfig, name string) (assembly.AgentConfig, bool) {
	for _, agent := range agents {
		if strings.EqualFold(strings.TrimSpace(agent.Name), name) {
			return agent, true
		}
	}
	return assembly.AgentConfig{}, false
}
