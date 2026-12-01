package gatewayapp

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

func TestDesktopWorldJSONOutputKeyOnlyForVerifiedProductBindings(t *testing.T) {
	for _, tc := range []struct {
		plugin, server, method, name, fingerprint string
		direct, want                              bool
	}{
		{"desktop-world", "dtw", "apps", "dtw__apps", "revision", true, true},
		{"desktop-world", "desktop-world", "exec", "desktop_world__exec", "revision", true, true},
		{"desktop-world", "desktop-world", "exec", "other", "revision", true, false},
		{"desktop-world", "dtw", "api", "dtw__api", "revision", true, false},
		{"desktop-world", "dtw", "apps", "dtw__apps", "", true, false},
		{"desktop-world", "dtw", "apps", "dtw__apps", "revision", false, false},
		{"unrelated", "dtw", "apps", "dtw__apps", "revision", true, false},
	} {
		def := tool.Definition{Name: tc.name, Metadata: map[string]any{
			mcp.MetadataKind: mcp.KindTool, mcp.MetadataPluginID: tc.plugin, mcp.MetadataServer: tc.server, mcp.MetadataTool: tc.method,
			mcp.MetadataModelFunction: tc.direct, mcp.MetadataSourceFingerprint: tc.fingerprint,
		}}
		if key := desktopWorldJSONOutputKey(def); (key == "dev.caelis.dtw/output") != tc.want || !tc.want && key != "" {
			t.Errorf("%+v: output option key = %q", tc, key)
		}
	}
}
