package configstore

import (
	"strings"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/modelprofile/builder"
)

// refreshProviderProfiles derives provider labels and speed capabilities from
// the current endpoint and catalog. ACP capabilities remain peer-discovered snapshots and are checked
// again by session configuration before execution.
func refreshProviderProfiles(doc *AppConfig, catalog *modelcatalog.Store) {
	for index, profile := range doc.ModelProfiles.Profiles {
		if profile.Kind() != modelprofile.BackendProvider {
			continue
		}
		for _, configured := range doc.Models.Configs {
			if configured.ID != profile.Backend.Provider.ModelConfigID {
				continue
			}
			for _, endpoint := range doc.Models.ProviderEndpoints {
				if strings.EqualFold(strings.TrimSpace(endpoint.ID), strings.TrimSpace(configured.ProviderEndpointID)) && strings.TrimSpace(endpoint.ID) != "" {
					configured = modelconfig.MergeConfigProviderEndpointWithCatalog(catalog, configured, endpoint)
					break
				}
			}
			fresh, err := builder.FromProviderWithCatalog(catalog, configured)
			if err == nil {
				doc.ModelProfiles.Profiles[index].Speed = fresh.Speed
				doc.ModelProfiles.Profiles[index].DisplayName = fresh.DisplayName
			}
			break
		}
	}
}
