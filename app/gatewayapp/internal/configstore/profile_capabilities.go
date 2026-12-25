package configstore

import (
	"reflect"
	"strings"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/modelprofile/builder"
)

// providerDefaults reconstructs the same endpoint-scoped values for both
// hydration and omission. ACP selectors belong to the negotiated profile.
func providerDefaults(doc AppConfig, catalog *modelcatalog.Store) map[string]modelprofile.ModelProfile {
	endpoints := make(map[string]modelconfig.ProviderEndpointConfig)
	for _, e := range doc.Models.ProviderEndpoints {
		endpoints[strings.ToLower(strings.TrimSpace(e.ID))] = e
	}
	defaults := make(map[string]modelprofile.ModelProfile)
	for _, cfg := range doc.Models.Configs {
		if ep, ok := endpoints[cfg.ProviderEndpointID]; ok {
			cfg = modelconfig.MergeConfigProviderEndpointWithCatalog(catalog, cfg, ep)
		}
		if p, err := builder.FromProviderWithCatalog(catalog, cfg); err == nil {
			defaults[cfg.ID] = p
		}
	}
	return defaults
}

func refreshProviderProfiles(doc *AppConfig, catalog *modelcatalog.Store) {
	defaults := providerDefaults(*doc, catalog)
	aliases := map[string]string{}
	for _, cfg := range doc.Models.Configs {
		aliases[cfg.ID] = cfg.Alias
	}
	for i := range doc.ModelProfiles.Profiles {
		p := &doc.ModelProfiles.Profiles[i]
		if p.Kind() != modelprofile.BackendProvider {
			continue
		}
		fresh, ok := defaults[p.Backend.Provider.ModelConfigID]
		if !ok {
			continue
		}
		// The old generated label was the provider alias.
		if p.DisplayName == "" || p.DisplayName == aliases[p.Backend.Provider.ModelConfigID] {
			p.DisplayName = fresh.DisplayName
		}
		if reflect.ValueOf(p.Effort).IsZero() {
			p.Effort = fresh.Effort
			if p.ID == doc.ModelProfiles.DefaultProfileID && doc.ModelProfiles.DefaultEffort == "" {
				doc.ModelProfiles.DefaultEffort = p.Effort.DefaultEffort
			}
		}
		if reflect.ValueOf(p.Speed).IsZero() {
			p.Speed = fresh.Speed
		}
	}
}
