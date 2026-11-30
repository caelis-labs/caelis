package gatewayapp

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	skillfs "github.com/caelis-labs/caelis/agent-sdk/skill/fs"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// Explicit profiles select native packages independently of Host registrations.
// The ordinary Control parser remains the sole owner of package identity and
// policy. Host proxies change only launch, never package identity or policy.
func applicationPluginContributions(profile sessionprofile.Profile, paths plugin.RuntimePaths) (plugin.Contributions, error) {
	var out plugin.Contributions
	seen := map[string]bool{}
	for _, selected := range profile.Plugins {
		canonical, err := filepath.EvalSymlinks(selected.Root)
		if err != nil || canonical != selected.Root {
			return out, fmt.Errorf("native plugin root %q must remain its canonical package directory", selected.Root)
		}
		contributions, err := plugin.ResolveContributions([]plugin.Config{{Root: selected.Root, Enabled: true}}, paths)
		if err != nil {
			return out, err
		}
		source := contributions.Sources[0]
		if source.Root != selected.Root {
			return out, fmt.Errorf("native plugin root changed during assembly")
		}
		if source.ID == "desktop-world" && !profile.HasToolSet(sessionprofile.ToolSetComputerUse) {
			continue
		}
		if source.ID == "application" || seen[source.ID] {
			return out, fmt.Errorf("duplicate or reserved native plugin identity %q", source.ID)
		}
		seen[source.ID] = true
		for _, plain := range profile.MCPServers {
			if plain.WorkDir != "" && plugin.PathWithinRoot(source.Root, plain.WorkDir) {
				return out, fmt.Errorf("plugin %q also selected as an ordinary MCP service", source.ID)
			}
		}
		for _, proxy := range selected.MCPServers {
			found := false
			for i := range contributions.MCPServerSpecs {
				spec := &contributions.MCPServerSpecs[i]
				if spec.Name != proxy.Name {
					continue
				}
				found = true
				spec.Transport, spec.Command = proxy.Transport, proxy.Command
				spec.Args, spec.WorkDir = append([]string(nil), proxy.Args...), proxy.WorkDir
				spec.URL, spec.Headers, spec.Env = "", nil, nil
				spec.DataDir, spec.DataDirRoot = "", ""
				spec.CleanEnvironment = true
			}
			if !found {
				return out, fmt.Errorf("native plugin %q does not declare proxy server %q", source.ID, proxy.Name)
			}
		}
		out.Sources = append(out.Sources, source)
		out.SkillBundles = append(out.SkillBundles, contributions.SkillBundles...)
		out.MCPServerSpecs = append(out.MCPServerSpecs, contributions.MCPServerSpecs...)
	}
	// Explicit Session selection has no priority fallback between two sources
	// with the same projected namespace. Reject ambiguity before starting either.
	if len(profile.Plugins) != 0 {
		if err := validateApplicationMCPNamespaces(profile, out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func validateApplicationMCPNamespaces(profile sessionprofile.Profile, out plugin.Contributions) error {
	specs, err := mergeRuntimeMCPSpecs(applicationMCPSpecs(profile), out.MCPServerSpecs)
	if err != nil {
		return err
	}
	for i, spec := range specs {
		prefix := mcp.ServerToolNamePrefix(spec.Name)
		for _, prior := range specs[:i] {
			other := mcp.ServerToolNamePrefix(prior.Name)
			if strings.HasPrefix(prefix, other) || strings.HasPrefix(other, prefix) {
				return fmt.Errorf("explicit MCP sources have overlapping namespaces: %q and %q", spec.Name, prior.Name)
			}
		}
	}
	return nil
}

func applicationPluginPaths(storeDir, sessionID, workspace string) plugin.RuntimePaths {
	// Native profile extensions never share PLUGIN_DATA with standalone Host
	// registrations or another Session. Package files remain externally owned.
	return plugin.RuntimePaths{ProductStoreDir: storeDir, StoreDir: filepath.Join(storeDir, "session-plugins", fmt.Sprintf("%x", sha256.Sum256([]byte(sessionID)))), WorkspaceDir: workspace}
}

// Explicit package selection has no Skill overlay priority. Scan through the
// existing SDK parser, but reject colliding canonical names before deduplication.
func applicationPluginSkills(bundles []skill.PluginBundle) ([]skill.Meta, error) {
	var out []skill.Meta
	seen := map[string]bool{}
	for _, bundle := range bundles {
		metas := skillfs.DiscoverPluginBundleMeta([]skill.PluginBundle{bundle})
		for _, meta := range metas {
			key := strings.ToLower(meta.Name)
			if seen[key] {
				return nil, fmt.Errorf("native plugin Skill name %q is duplicated", meta.Name)
			}
			seen[key] = true
			out = append(out, meta)
		}
	}
	return out, nil
}

// Explicit tool sets control the product package independently of optional plugins.
func applicationRuntimePluginContributions(productDefaults plugin.BuiltinPackage, profile sessionprofile.Profile, paths plugin.RuntimePaths, defaults ...plugin.Config) (plugin.Contributions, error) {
	optional, err := applicationPluginContributions(profile, paths)
	if err != nil {
		return plugin.Contributions{}, err
	}
	if !profile.HasToolSet(sessionprofile.ToolSetComputerUse) {
		return optional, validateApplicationMCPNamespaces(profile, optional)
	}
	// Admission validates explicit selections. An unavailable default must
	// not reject an unrelated package or Session configuration request.
	selectedProduct := false
	for _, source := range optional.Sources {
		selectedProduct = selectedProduct || source.ID == "desktop-world"
	}
	var combined plugin.Contributions
	if selectedProduct {
		combined, err = productDefaults.Select(optional, paths, defaults...)
		if err != nil {
			return combined, err
		}
	} else {
		combined = productDefaults.Available(optional, paths, defaults...)
	}
	if err := validateApplicationMCPNamespaces(profile, combined); err != nil {
		return plugin.Contributions{}, err
	}
	return combined, nil
}

func pluginSourceStatus(source plugin.Source) sessionprofile.PluginStatus {
	status := sessionprofile.PluginStatus{ID: source.ID, Root: source.Root, Version: source.Version, Status: "assembled", Warning: source.Error}
	if strings.HasPrefix(source.Status, "unsupported on ") {
		status.Warning = source.Status
	}
	if status.Warning != "" {
		status.Status = "failed"
	}
	return status
}

func (s *runtimeComposition) resolveApplicationPlugins(profile sessionprofile.Profile, paths plugin.RuntimePaths) (plugin.Contributions, error) {
	doc, err := s.loadGatewayAppConfig()
	if err != nil {
		return plugin.Contributions{}, err
	}
	contributions, err := applicationRuntimePluginContributions(s.authorities.productDefaults, profile, paths, doc.Plugins...)
	if err != nil {
		return contributions, errorcode.Wrap(errorcode.InvalidArgument, fmt.Sprintf("native plugin selection is invalid: %v", err), err)
	}
	return contributions, nil
}
