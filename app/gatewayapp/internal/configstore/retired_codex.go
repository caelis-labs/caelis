package configstore

import (
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

// ConfigStore discards direct Codex records before validation or credential
// migration until schemas containing that provider are no longer supported.
// Model names and ACP connection names are deliberately outside this test.
func retiredCodex(provider string, api model.APIType, ref string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "openai-codex":
		return true
	}
	return strings.EqualFold(strings.TrimSpace(string(api)), "openai_codex") || strings.EqualFold(strings.TrimSpace(ref), "codex:default")
}

func discardRetiredCodex(doc *AppConfig) {
	endpoints := map[string]bool{}
	removed := map[string]bool{}
	key := func(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
	doc.Models.ProviderEndpoints = slices.DeleteFunc(doc.Models.ProviderEndpoints, func(e modelconfig.ProviderEndpointConfig) bool {
		if !retiredCodex(e.Provider, e.API, e.CredentialRef) {
			return false
		}
		if e.ID != "" {
			endpoints[key(e.ID)] = true
		}
		return true
	})
	doc.Models.Configs = slices.DeleteFunc(doc.Models.Configs, func(c modelconfig.Config) bool {
		if !endpoints[key(c.ProviderEndpointID)] && !retiredCodex(c.Provider, c.API, c.CredentialRef) {
			return false
		}
		if c.ID != "" {
			removed[key(c.ID)] = true
		}
		if c.Alias != "" && key(c.Alias) == key(doc.Models.DefaultAlias) || c.ID != "" && key(c.ID) == key(doc.Models.DefaultID) {
			doc.Models.DefaultAlias = ""
			doc.Models.DefaultID = ""
		}
		return true
	})
	for _, profile := range slices.Clone(doc.ModelProfiles.Profiles) {
		if p := profile.Backend.Provider; p != nil && removed[key(p.ModelConfigID)] {
			doc.AgentBindings, _ = agentbinding.RemoveProfileBindings(doc.AgentBindings, profile.ID)
			doc.ModelProfiles = modelprofile.Remove(doc.ModelProfiles, profile.ID)
		}
	}
}
