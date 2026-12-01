package mcp

import (
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHostResultMetaKeepsOnlyBoundedExtensionData(t *testing.T) {
	t.Parallel()
	meta := hostResultMeta(mcpsdk.Meta{
		"progressToken":                      "ephemeral",
		"io.modelcontextprotocol/serverInfo": map[string]string{"name": "SDK-injected"},
		"mcp/evidence":                       "reserved",
		"dev.caelis.dtw/too-large":           strings.Repeat("x", maxHostMetadataBytes),
		"dev.caelis.dtw/action-summary":      map[string]string{"execution_id": "exe_01"},
	})
	if len(meta) != 1 || string(meta["dev.caelis.dtw/action-summary"]) != `{"execution_id":"exe_01"}` {
		t.Fatalf("retained unexpected metadata: %v", meta)
	}
}
