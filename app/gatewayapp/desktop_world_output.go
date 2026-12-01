package gatewayapp

import (
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/toolpolicy"
)

// Authorize only a format choice for this product-owned binding. JS cannot
// supply a metadata key, replace MCP protocol data or broaden tool admission.
func desktopWorldJSONOutputKey(def tool.Definition) string {
	if !toolpolicy.IsDesktopWorld(def) || !mcp.IsModelFunction(def) {
		return ""
	}
	method, _ := def.Metadata[mcp.MetadataTool].(string)
	server, _ := def.Metadata[mcp.MetadataServer].(string)
	source, _ := def.Metadata[mcp.MetadataSourceFingerprint].(string)
	if source == "" || def.Name != mcp.ServerToolNamePrefix(server)+method || method != "apps" && method != "exec" {
		return ""
	}
	return "dev.caelis.dtw/output"
}

func enableDesktopWorldJSONOutput(tools []tool.Tool) {
	for _, candidate := range tools {
		if script, ok := candidate.(*codemode.Tool); ok {
			script.JSONOutputMetadataKey = desktopWorldJSONOutputKey
		}
	}
}
