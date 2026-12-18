package plugin

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/skill/fs"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

// The archive exercises Core extraction, version selection and cache verification
// using inert text files. Its configured command is never launched.
func fixtureRelease(t *testing.T) desktopWorldRelease {
	t.Helper()
	version := pinnedDesktopWorldTestVersion(t)
	files := map[string]string{
		"plugin.json":         fmt.Sprintf(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"desktop-world","version":%q}`, version),
		"mcp.json":            `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"dtw":{"type":"stdio","command":"./bin/fixture.txt","args":["mcp"]}}}`,
		"bin/fixture.txt":     "inert package fixture",
		"skills/dtw/SKILL.md": "---\nname: dtw\ndescription: Fixture.\n---\n",
	}
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for name, body := range files {
		w, err := archive.Create("fixture/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	bundle, err := readDesktopWorldRelease(builtinPlatform{Archive: "fixture.zip", ArchiveHash: fmt.Sprintf("%x", sha256.Sum256(data.Bytes()))}, version, data.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func TestProductDesktopWorldPackageAndHostPaths(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Setenv("DISPLAY", ":41")
		t.Setenv("DTW_X11_SESSION", "c42")
		t.Setenv("XAUTHORITY", "/fixture/Xauthority")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/fixture/bus")
		t.Setenv("CAELIS_TEST_PRIVATE_ENV", "keep out of MCP")
	}
	bundle := fixtureRelease(t)
	store := t.TempDir()
	first, err := bundle.contributions(RuntimePaths{ProductStoreDir: store, StoreDir: filepath.Join(store, "session-one")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := bundle.contributions(RuntimePaths{ProductStoreDir: store, StoreDir: filepath.Join(store, "session-two")})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.MCPServerSpecs) != 1 || len(first.SkillBundles) != 1 || len(first.Sources) != 1 {
		t.Fatal("fixed package was split or duplicated")
	}
	if err := validateProductPair(first); err != nil {
		t.Fatal(err)
	}
	a, b := first.MCPServerSpecs[0], second.MCPServerSpecs[0]
	if a.PackageRoot != b.PackageRoot || a.DataDir != b.DataDir || a.PackageVersion != pinnedDesktopWorldTestVersion(t) {
		t.Fatal("default package launch differs across Session paths")
	}
	if a.Command != filepath.Join(a.PackageRoot, "bin", filepath.Base(a.Command)) || (builtinDesktopWorldTarget != "" && !slices.Equal(a.Args, []string{"mcp"})) ||
		(builtinDesktopWorldTarget != "" && !slices.Equal(a.PrefixTools, []string{"apps", "exec"})) {
		t.Fatal("fixed package did not use its standard stdio executable")
	}
	if runtime.GOOS == "linux" && (!a.CleanEnvironment || a.Env["DISPLAY"] != ":41" ||
		a.Env["XAUTHORITY"] != "/fixture/Xauthority" || a.Env["DBUS_SESSION_BUS_ADDRESS"] != "unix:path=/fixture/bus" ||
		a.Env["DTW_X11_SESSION"] != "c42" || a.Env["CAELIS_TEST_PRIVATE_ENV"] != "") {
		t.Fatal("Linux builtin did not retain the clean environment and forward the X11 session")
	}
}

// Start the actual embedded release through the production stdio factory. This
// is headless by default. An explicitly named fixture enables read-only desktop checks.
func TestProductDesktopWorldMCPStartup(t *testing.T) {
	if builtinDesktopWorldTarget == "" {
		t.Skip("no official package for this build target")
	}
	store := os.Getenv("CAELIS_DTW_INTEGRATION_STORE")
	if !filepath.IsAbs(store) {
		t.Skip("requires a persistent absolute CAELIS_DTW_INTEGRATION_STORE for the official release")
	}
	contributions, err := BuiltinPackage(ProductContributions).Select(Contributions{}, RuntimePaths{ProductStoreDir: store, StoreDir: filepath.Join(store, "session")}, desktopWorldOverrideTestPackage(t, "0.1.1"))
	if err != nil || len(contributions.MCPServerSpecs) != 1 || len(contributions.SkillBundles) != 1 {
		t.Fatalf("paired builtin package = %+v, %v", contributions, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	spec := contributions.MCPServerSpecs[0]
	bundle, err := desktopWorldBundle()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(spec.Command)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(binary)) != bundle.platform.BinaryHash {
		t.Fatalf("selected executable does not match the official pin: %v", err)
	}
	manager, err := mcp.NewManager(ctx, contributions.MCPServerSpecs, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-manager.Initialized():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var names []string
	tools := map[string]tool.Tool{}
	for _, candidate := range manager.PrefixTools() {
		definition := candidate.Definition()
		name, _ := definition.Metadata[mcp.MetadataTool].(string)
		names = append(names, name)
		tools[name] = candidate
		if definition.Metadata[mcp.MetadataPluginID] != spec.PluginID || definition.Metadata[mcp.MetadataServer] != spec.Name {
			t.Fatal("catalog lost configured plugin or server identity")
		}
	}
	if !slices.Equal(names, []string{"apps", "exec"}) || len(manager.Tools()) != 2 {
		t.Fatalf("builtin tools = %v", names)
	}

	t.Run("mixed desktop fixture and model parts", func(t *testing.T) {
		app := os.Getenv("CAELIS_DTW_TEST_APP")
		if app == "" {
			t.Skip("set CAELIS_DTW_TEST_APP to the exact ID of an owned test app")
		}
		call := func(method string, args map[string]any) tool.Result {
			t.Helper()
			input, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			selected := tools[method]
			result, err := selected.Call(ctx, tool.Call{ID: "builtin-" + method, Name: selected.Definition().Name, Input: input})
			if err != nil {
				t.Fatalf("%s failed: %v", method, err)
			}
			if _, ok := result.Structured(); ok {
				t.Fatalf("%s default mixed receipt unexpectedly has structured content", method)
			}
			return result
		}
		inventory := call("apps", map[string]any{"query": app, "state": "running"})
		if len(inventory.Content) != 1 {
			t.Fatalf("apps should expose exactly one text block, got %d", len(inventory.Content))
		}
		appText, ok := inventory.Content[0].(tool.Text)
		if !ok {
			t.Fatalf("apps expected MCP text, got %T", inventory.Content[0])
		}
		found := false
		for line := range strings.SplitSeq(string(appText), "\n") {
			row, ok := strings.CutPrefix(line, "  ")
			if !ok {
				continue
			}
			var id string
			if json.NewDecoder(strings.NewReader(row)).Decode(&id) == nil && id == app {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("apps lacks an indented owned fixture row: %q", appText)
		}
		view := call("exec", map[string]any{"app": app, "source": "await app.look({full:true}); await app.capture();"})
		parts := tool.ModelParts(view.Content)
		if len(parts) != 2 || parts[0].Text == nil || !strings.Contains(parts[0].Text.Text, "\n  ") ||
			parts[1].Media == nil || parts[1].Media.MimeType != "image/png" || parts[1].Media.Source.Data == "" {
			t.Fatal("expected one indented model text part followed by one PNG part")
		}
		image, ok := view.Content[1].(tool.Image)
		if !ok {
			t.Fatal("the PNG must be an independent MCP image block")
		}
		if config, err := png.DecodeConfig(bytes.NewReader(image.Data)); err != nil || config.Width == 0 || config.Height == 0 {
			t.Fatalf("screenshot is not a nonempty PNG: %v", err)
		}
	})

}

func TestProductDesktopWorldExtractsOfficialArchiveUnderPrivateUmask(t *testing.T) {
	if builtinDesktopWorldTarget == "" || runtime.GOOS == "windows" {
		t.Skip("requires a POSIX target with an official embedded archive")
	}
	const child = "CAELIS_DTW_TEST_PRIVATE_UMASK_CHILD"
	if os.Getenv(child) != "1" {
		// Set only the child's umask so other Go tests keep their permissions.
		cmd := exec.CommandContext(t.Context(), "sh", "-c", `umask 077; exec "$@"`, "dtw-umask-test",
			os.Args[0], "-test.run=^TestProductDesktopWorldExtractsOfficialArchiveUnderPrivateUmask$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("private umask child: %v\n%s", err, output)
		}
		t.Logf("private umask child:\n%s", output)
		return
	}
	store := t.TempDir()
	paths := RuntimePaths{StoreDir: store}
	packageInfo, err := ProductContributions(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(packageInfo.MCPServerSpecs) != 1 || len(packageInfo.SkillBundles) != 1 || len(packageInfo.Sources) != 1 ||
		packageInfo.Sources[0].Status != "builtin" || !slices.Equal(packageInfo.MCPServerSpecs[0].PrefixTools, []string{"apps", "exec"}) {
		t.Fatalf("official package lost its paired contributions: %+v", packageInfo)
	}
	command := packageInfo.MCPServerSpecs[0].Command
	root := packageInfo.Sources[0].Root
	bundle, err := desktopWorldBundle()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(root, command)
	if err != nil {
		t.Fatal(err)
	}
	executable := slices.IndexFunc(bundle.files, func(file builtinRuntimeFile) bool { return file.path == relative })
	if executable < 0 || bundle.files[executable].mode.Perm()&0o100 == 0 {
		t.Fatal("official executable is missing its archive execute mode")
	}
	checkMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s mode = %#o, want %#o", path, info.Mode().Perm(), want)
		}
	}
	for _, dir := range []string{filepath.Join(store, "builtin-plugins"), filepath.Dir(root), root, filepath.Dir(command)} {
		checkMode(dir, 0o700)
	}
	const want = 0o700
	checkMode(command, want)
	checkMode(filepath.Join(root, "plugin.json"), 0o600)
	probe := filepath.Join(store, "unchanged-umask")
	if err := os.WriteFile(probe, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	checkMode(probe, 0o600)
	if _, err := ProductContributions(paths); err != nil {
		t.Fatalf("reopen verified package: %v", err)
	}
	// An older cache with extra execute bits remains valid when the host
	// can execute the file. Lack of actual execute access is still rejected.
	if err := os.Chmod(command, 0o711); err != nil {
		t.Fatal(err)
	}
	if _, err := ProductContributions(paths); err != nil {
		t.Fatalf("existing executable cache with different archive permissions: %v", err)
	}
	if err := os.Chmod(command, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProductContributions(paths); err == nil || !strings.Contains(err.Error(), "invalid builtin file mode") {
		t.Fatalf("existing cache with changed execute bits was accepted: %v", err)
	}
	checkMode(command, 0o600)
	t.Logf("official %s archive executable %#o, staged %#o and verified under umask 0077", bundle.platform.Target, bundle.files[executable].mode.Perm(), want)
}

func TestProductDesktopWorldRuntimeIgnoresUnrelatedFiles(t *testing.T) {
	bundle := fixtureRelease(t)
	store := t.TempDir()
	root, err := bundle.materialize(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(root, "%SystemDrive%", "ProgramData", "Microsoft", "Windows", "Caches")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "cversions.2.db"), []byte("Shell cache"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BUILD.json"), []byte("unrelated runtime metadata"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.materialize(t.Context(), store); err != nil {
		t.Fatalf("unrelated files prevented package activation: %v", err)
	}
}

func TestAvailableProductDesktopWorldFailureKeepsOtherPlugin(t *testing.T) {
	bundle := fixtureRelease(t)
	paths := RuntimePaths{StoreDir: t.TempDir()}
	fixed, err := bundle.contributions(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixed.MCPServerSpecs[0].Command, []byte("damaged executable"), 0600); err != nil {
		t.Fatal(err)
	}
	other := desktopWorldOverrideTestPackage(t, "development")
	other.ID = "other-plugin"
	optional, err := ResolveContributions([]Config{other}, paths)
	if err != nil {
		t.Fatal(err)
	}
	got := BuiltinPackage(bundle.contributions).Available(optional, paths)
	if len(got.Sources) != 2 || got.Sources[0].ID != "desktop-world" || got.Sources[0].Status != "failed" || !strings.Contains(got.Sources[0].Error, "builtin file checksum mismatch: bin") {
		t.Fatalf("failed package diagnostic = %+v", got.Sources)
	}
	if len(got.MCPServerSpecs) != 1 || got.MCPServerSpecs[0].PluginID != "other-plugin" || len(got.SkillBundles) != 1 || got.SkillBundles[0].Plugin != "other-plugin" {
		t.Fatalf("unrelated package was suppressed or broken package remained active: %+v", got)
	}
}

func TestProductDesktopWorldConcurrentMaterializationAndTamper(t *testing.T) {
	bundle := fixtureRelease(t)
	store := t.TempDir()
	var wg sync.WaitGroup
	roots := make(chan string, 8)
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { root, err := bundle.materialize(context.Background(), store); roots <- root; errs <- err })
	}
	wg.Wait()
	close(roots)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	root := ""
	for candidate := range roots {
		if root != "" && root != candidate {
			t.Fatal("concurrent materialization published different sources")
		}
		root = candidate
	}
	contributions, err := bundle.contributions(RuntimePaths{StoreDir: store})
	if err != nil {
		t.Fatal(err)
	}
	metas := fs.DiscoverPluginBundleMeta(contributions.SkillBundles)
	if len(metas) != 1 || !PathWithinRoot(root, metas[0].Path) {
		t.Fatalf("builtin Skill = %+v", metas)
	}
	skill := metas[0].Path
	if err := os.WriteFile(skill, []byte("changed bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.materialize(context.Background(), store); err == nil {
		t.Fatal("tampered package was accepted/repaired")
	}
	data, _ := os.ReadFile(skill)
	if string(data) != "changed bytes" {
		t.Fatal("cache validation overwrote existing content")
	}
}

func TestProductDesktopWorldRejectsRedirectedCache(t *testing.T) {
	bundle := fixtureRelease(t)
	store := t.TempDir()
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(store, "builtin-plugins")); err != nil {
		t.Skip("symlink creation unavailable")
	}
	if _, err := bundle.materialize(context.Background(), store); err == nil {
		t.Fatal("builtin cache followed a foreign directory")
	}
	entries, _ := os.ReadDir(other)
	if len(entries) != 0 {
		t.Fatal("materialization wrote through redirected cache")
	}
}

func TestProductIdentityAliasRemainsVisibleWithoutRegistryMutation(t *testing.T) {
	root := t.TempDir()
	writeAgentPluginFile(t, root, "plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"desktop-world","version":"0.1.3"}`)
	cfg := Config{ID: "user-alias", Root: root, Enabled: true}
	if !IsProductPlugin(cfg) {
		t.Fatal("manifest identity escaped fixed contribution ownership")
	}
	host := &memoryHost{dir: t.TempDir(), state: State{Plugins: []Config{cfg}}}
	info, err := NewService(host).Inspect(t.Context(), "user-alias")
	if err != nil || info.Status == "shadowed" || info.Version != "0.1.3" {
		t.Fatal("user override was hidden by the embedded fallback")
	}
	if len(host.mutations) != 0 {
		t.Fatal("source projection changed user installation")
	}
}

func pinnedDesktopWorldTestVersion(t *testing.T) string {
	t.Helper()
	pin, err := pinnedDesktopWorld()
	if err != nil {
		t.Fatal(err)
	}
	return pin.Version
}
