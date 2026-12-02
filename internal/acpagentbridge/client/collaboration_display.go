package client

import (
	"slices"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/control/collaboration"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
)

// Retain only bounded, pending display identities, scoped to the remote Session.
const (
	maxPendingCollaborationDisplays = 256
	maxCollaborationDisplayIDBytes  = 1024
)

type collaborationCall struct {
	sessionID string
	callID    string
}

// normalizeCollaborationDisplay runs on the ordered notification path before it
// branches into live display and durable history. The hint is display-only.
func (c *Client) normalizeCollaborationDisplay(sessionID string, update Update) Update {
	switch typed := update.(type) {
	case ToolCall:
		key := collaborationCall{sessionID, typed.ToolCallID}
		typed.Meta = c.collaborationDisplayMeta(key, typed.Meta, typed.Kind, typed.Name, typed.Status, false)
		return typed
	case ToolCallUpdate:
		key := collaborationCall{sessionID, typed.ToolCallID}
		_, replacedName := typed.RawPatch["name"]
		typed.Meta = c.collaborationDisplayMeta(key, typed.Meta, stringValue(typed.Kind), typed.Name, stringValue(typed.Status), !replacedName)
		return typed
	default:
		return update
	}
}

func (c *Client) collaborationDisplayMeta(key collaborationCall, meta map[string]any, kind string, name *string, status string, inherit bool) map[string]any {
	meta = withoutDisplayMetaKeys(meta, displayMetaCollaborationKey)
	if c.cfg.MCPGrant == nil || !slices.ContainsFunc(c.cfg.MCPServers, func(server acpsdk.McpServer) bool {
		return server.Stdio != nil && server.Stdio.Name == collaboration.MCPServerName
	}) {
		return meta
	}

	toolName := c.collaborationDisplayName(meta, kind, name)
	if toolName == "" && inherit && name == nil && (kind == "" || kind == toolKindOther) && acpmeta.ToolName(meta) == "" {
		if _, hasMCPIdentity := meta["codex/mcp_tool"]; !hasMCPIdentity {
			toolName = c.pendingCollaborationDisplays[key]
		}
	}
	switch status {
	case "completed", "failed", "cancelled", "canceled", "interrupted":
		delete(c.pendingCollaborationDisplays, key)
	default:
		if toolName == "" {
			delete(c.pendingCollaborationDisplays, key)
		} else if key.sessionID != "" && key.callID != "" && len(key.sessionID)+len(key.callID) <= maxCollaborationDisplayIDBytes &&
			(c.pendingCollaborationDisplays[key] != "" || len(c.pendingCollaborationDisplays) < maxPendingCollaborationDisplays) {
			if c.pendingCollaborationDisplays == nil {
				c.pendingCollaborationDisplays = make(map[collaborationCall]string)
			}
			c.pendingCollaborationDisplays[key] = toolName
		}
	}
	if toolName == "" {
		return meta
	}
	return withDisplayMetaValues(meta, map[string]any{displayMetaCollaborationKey: toolName})
}

func (c *Client) collaborationDisplayName(meta map[string]any, kind string, name *string) string {
	if kind != "" && kind != toolKindOther {
		return ""
	}
	var toolName string
	if name != nil {
		// Antigravity ACP supplies the qualified MCP identity in standard name.
		var qualified bool
		toolName, qualified = strings.CutPrefix(*name, "mcp_"+collaboration.MCPServerName+"_")
		if !qualified {
			return ""
		}
	} else if c.cfg.HostedAdapterID == "codex" && acpmeta.ToolName(meta) == "" {
		mcp, _ := meta["codex/mcp_tool"].(map[string]any)
		if mapString(mcp, "server") == collaboration.MCPServerName {
			toolName = mapString(mcp, "name")
		}
	}
	switch toolName {
	case names.StartThread, names.SendMessage, "ListThreads", "ReadThread", "WaitThread", "ReadMessages":
		return toolName
	default:
		return ""
	}
}
