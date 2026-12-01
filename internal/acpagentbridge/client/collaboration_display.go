package client

import (
	"slices"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
)

// normalizeCollaborationDisplay runs only at wire ingress. A display hint
// requires our own MCP injection and an exact provider tool identity. Neither
// the reported name nor the hint participates in execution or approval.
func (c *Client) normalizeCollaborationDisplay(update Update) Update {
	switch typed := update.(type) {
	case ToolCall:
		typed.Meta = c.collaborationDisplayMeta(typed.Meta, typed.Kind, typed.Name)
		return typed
	case ToolCallUpdate:
		typed.Meta = c.collaborationDisplayMeta(typed.Meta, stringValue(typed.Kind), typed.Name)
		return typed
	default:
		return update
	}
}

func (c *Client) collaborationDisplayMeta(meta map[string]any, kind string, name *string) map[string]any {
	meta = withoutDisplayMetaKeys(meta, displayMetaCollaborationKey)
	if kind != "" && kind != toolKindOther || c.cfg.MCPGrant == nil || !slices.ContainsFunc(c.cfg.MCPServers, func(server acpsdk.McpServer) bool {
		return server.Stdio != nil && server.Stdio.Name == collaboration.MCPServerName
	}) {
		return meta
	}
	var toolName string
	if c.cfg.HostedAdapterID == "codex" && name == nil && acpmeta.ToolName(meta) == "" {
		mcp, _ := meta["codex/mcp_tool"].(map[string]any)
		if mapString(mcp, "server") == collaboration.MCPServerName {
			toolName = mapString(mcp, "name")
		}
	} else if name != nil {
		// Antigravity ACP supplies the qualified MCP identity in standard name.
		var qualified bool
		toolName, qualified = strings.CutPrefix(*name, "mcp_"+collaboration.MCPServerName+"_")
		if !qualified {
			return meta
		}
	}
	switch toolName {
	case names.StartThread, names.SendMessage, "ListThreads", "ReadThread", "WaitThread", "ReadMessages":
		return withDisplayMetaValues(meta, map[string]any{displayMetaCollaborationKey: toolName})
	default:
		return meta
	}
}
