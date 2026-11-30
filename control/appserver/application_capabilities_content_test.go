package appserver

import (
	"context"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func TestNativePluginsCapabilityRequiresHostAssembly(t *testing.T) {
	service := &SessionProfileService{config: SessionProfileServiceConfig{ValidateProfile: func(context.Context, sessionprofile.Profile) error { return nil }, MCPStatus: func(context.Context, string, uint64) sessionprofile.MCPStatus { return sessionprofile.MCPStatus{} }}}
	for _, capability := range []string{sessionprofile.CapabilityNativePlugins, sessionprofile.CapabilityComputerUseToolSet} {
		service.config.NativePlugins = false
		if slices.Contains(service.Capabilities(), capability) {
			t.Fatalf("generic MCP/Skill callbacks advertised %s", capability)
		}
		service.config.NativePlugins = true
		if !slices.Contains(service.Capabilities(), capability) {
			t.Fatalf("native package Host assembly did not advertise %s", capability)
		}
	}
}
