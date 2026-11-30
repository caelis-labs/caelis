package gatewayapp

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/testenv/plugintest"
)

func TestFixedProductCapabilitiesSurviveOptionalEmptySelection(t *testing.T) {
	load, _ := plugintest.DesktopWorld(t)
	store := t.TempDir()
	for _, plugins := range [][]sessionprofile.Plugin{nil, {}} {
		got, err := applicationRuntimePluginContributions(load, sessionprofile.Profile{Plugins: plugins}, applicationPluginPaths(store, "native-session", t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Sources) != 1 || got.Sources[0].ID != "desktop-world" {
			t.Fatal("optional selection controlled the fixed product capability")
		}
	}
	inherited, err := resolveGatewayPluginContributions(load, nil, store, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(inherited.Sources) != 1 || inherited.Sources[0].ID != "desktop-world" {
		t.Fatal("ordinary Worker did not receive the product capability")
	}
}

func TestDesktopWorldOverridePrecedenceAcrossProfilesAndWorkers(t *testing.T) {
	makePackage := func(name, version string) string {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for path, body := range map[string]string{
			"plugin.json":                  `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"` + name + `","version":"` + version + `"}`,
			"mcp.json":                     `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"` + name + `":{"type":"stdio","command":"./server"}}}`,
			"server":                       "fixture; never launched",
			"skills/" + name + "/SKILL.md": "---\nname: " + name + "\ndescription: Selected package.\n---\n" + root,
		} {
			file := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	load, fixedRoot := plugintest.DesktopWorld(t)
	root := makePackage("desktop-world", "0.1.1")
	globalRoot := makePackage("desktop-world", "999.0.0")
	otherRoot := makePackage("other-plugin", "9999.0.0")
	defaults := []plugin.Config{{ID: "alias", Root: globalRoot, Enabled: true}, {ID: "other-plugin", Root: otherRoot, Enabled: true}}
	paths := applicationPluginPaths(t.TempDir(), "profile", t.TempDir())
	selected := sessionprofile.Profile{Plugins: []sessionprofile.Plugin{{Root: root, MCPServers: []sessionprofile.MCPServer{{Name: "desktop-world", Transport: "stdio", Command: "must-never-launch", WorkDir: root}}}}}
	got, err := applicationRuntimePluginContributions(load, selected, paths, defaults...)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sources) != 1 || got.Sources[0].Root != root || len(got.MCPServerSpecs) != 1 || got.MCPServerSpecs[0].PackageRoot != root || got.MCPServerSpecs[0].Command != "must-never-launch" || len(got.SkillBundles) != 1 || got.SkillBundles[0].PluginRoot != root {
		t.Fatal("explicit Session package and its bound host launch were split or duplicated")
	}
	for _, optional := range [][]sessionprofile.Plugin{nil, {}} {
		got, err = applicationRuntimePluginContributions(load, sessionprofile.Profile{Plugins: optional}, paths, defaults...)
		if err != nil || len(got.Sources) != 1 || got.Sources[0].Root != globalRoot || got.MCPServerSpecs[0].PackageRoot != globalRoot || got.SkillBundles[0].PluginRoot != globalRoot {
			t.Fatalf("Bot/Worker default or optional isolation = %+v, %v", got, err)
		}
	}
	// Omission and an explicit empty selection suppress both forms of DTW
	// override without affecting explicitly selected non-product packages.
	for _, dtw := range [][]sessionprofile.Plugin{nil, selected.Plugins} {
		for _, sets := range [][]sessionprofile.ToolSet{{}, {sessionprofile.ToolSetWeb}} {
			profile := sessionprofile.Profile{ToolSets: sets, Plugins: append([]sessionprofile.Plugin{{Root: otherRoot}}, dtw...)}
			got, err = applicationRuntimePluginContributions(load, profile, paths, defaults...)
			if err != nil || len(got.Sources) != 1 || got.Sources[0].Root != otherRoot ||
				len(got.MCPServerSpecs) != 1 || got.MCPServerSpecs[0].PluginID != "other-plugin" ||
				len(got.SkillBundles) != 1 || got.SkillBundles[0].Plugin != "other-plugin" {
				t.Fatalf("suppressed override or unrelated package assembly = %+v, %v", got, err)
			}
			profile.ToolSets = []sessionprofile.ToolSet{sessionprofile.ToolSetComputerUse}
			want := globalRoot
			if len(dtw) != 0 {
				want = root
			}
			got, err = applicationRuntimePluginContributions(load, profile, paths, defaults...)
			if err != nil || len(got.Sources) != 2 || !slices.ContainsFunc(got.Sources, func(source plugin.Source) bool {
				return source.ID == "desktop-world" && source.Root == want
			}) {
				t.Fatalf("opted-in override assembly = %+v, %v", got, err)
			}
		}
	}
	ordinary, err := resolveGatewayPluginContributions(load, defaults, paths.ProductStoreDir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(ordinary.Sources) != 2 || ordinary.Sources[0].Root != globalRoot {
		t.Fatal("inherited optional plugins or canonical DTW selection lost")
	}
	defaults[0].Enabled = false
	got, err = applicationRuntimePluginContributions(load, sessionprofile.Profile{}, paths, defaults...)
	if err != nil || len(got.Sources) != 1 || (got.Sources[0].Status != "builtin" || got.Sources[0].Root != fixedRoot) {
		t.Fatalf("disable did not restore builtin: %+v, %v", got, err)
	}
	selected.Plugins[0].Root = filepath.Join(root, "missing")
	if _, err = applicationRuntimePluginContributions(load, selected, paths, defaults...); err == nil {
		t.Fatal("broken explicit selection silently fell back")
	}
}

func TestFixedProductNamespaceCannotBeShadowedByOrdinaryMCP(t *testing.T) {
	for _, name := range []string{"dtw", "dtw__extra", "dtw--extra", "desktop-world", "desktop_world", "desktop-world__extra"} {
		for _, id := range []string{"", "user", "dtw", "desktop_world"} {
			_, err := mergeRuntimeMCPSpecs([]mcp.ServerSpec{{PluginID: id, Name: name}}, nil)
			if err == nil {
				t.Fatalf("MCP source %q with plugin ID %q shadowed the fixed tool namespace", name, id)
			}
		}
	}
	for _, name := range []string{"dtw", "desktop-world"} {
		got, err := mergeRuntimeMCPSpecs(nil, []plugin.MCPServerSpec{{PluginID: "desktop-world", Name: name}})
		if err != nil || len(got) != 1 || got[0].Name != name {
			t.Fatalf("selected DTW package lost its own namespace: %+v, %v", got, err)
		}
	}
	for _, name := range []string{"dtw-extra", "dtw_extra", "dtworld", "desktop-world-extra", "other"} {
		got, err := mergeRuntimeMCPSpecs([]mcp.ServerSpec{{Name: name}}, nil)
		if err != nil || len(got) != 1 {
			t.Fatalf("unrelated MCP namespace %q was reserved: %+v, %v", name, got, err)
		}
	}
}
