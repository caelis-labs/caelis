package client

import (
	"encoding/json"
	"testing"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/control/collaboration"
)

func TestCollaborationDisplayAtACPIngress(t *testing.T) {
	for _, tc := range []struct {
		name, wireName, codexServer, codexName, adapter, kind, want string
		injected                                                    bool
	}{
		{name: "agy spawn", wireName: "mcp_caelis_StartThread", kind: "other", injected: true, want: "StartThread"},
		{name: "agy send", wireName: "mcp_caelis_SendMessage", kind: "other", injected: true, want: "SendMessage"},
		{name: "agy list", wireName: "mcp_caelis_ListThreads", kind: "other", injected: true, want: "ListThreads"},
		{name: "third-party same server name", wireName: "mcp_caelis_ListThreads", kind: "other"},
		{name: "third-party same tool", wireName: "mcp_another_SendMessage", kind: "other", injected: true},
		{name: "similar server", wireName: "mcp_caelis_extra_ListThreads", kind: "other", injected: true},
		{name: "similar tool", wireName: "mcp_caelis_ListThreadsExtra", kind: "other", injected: true},
		{name: "previous namespace only in retained history", wireName: "mcp_caelis-collaboration_ListThreads", kind: "other", injected: true},
		{name: "conflicting kind", wireName: "mcp_caelis_SendMessage", kind: "execute", injected: true},
		{name: "title alone", kind: "other", injected: true},
		{name: "codex send", codexServer: "caelis", codexName: "SendMessage", adapter: "codex", kind: "other", injected: true, want: "SendMessage"},
		{name: "codex observe", codexServer: "caelis", codexName: "ReadMessages", adapter: "codex", kind: "other", injected: true, want: "ReadMessages"},
		{name: "codex foreign server", codexServer: "chat", codexName: "SendMessage", adapter: "codex", kind: "other", injected: true},
		{name: "codex standard name wins", wireName: "third-party", codexServer: "caelis", codexName: "SendMessage", adapter: "codex", kind: "other", injected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Update
			c := Client{cfg: Config{HostedAdapterID: tc.adapter, OnUpdate: func(env UpdateEnvelope) { got = env.Update }}}
			if tc.injected {
				c.cfg.MCPGrant = &testMCPGrant{}
				c.cfg.MCPServers = []acpsdk.McpServer{{Stdio: &acpsdk.McpServerStdio{Name: collaboration.MCPServerName}}}
			}
			// A remote cannot supply the normalized presentation marker itself.
			update := ToolCall{
				ToolCallID: "call-1", Title: "Run mcp_caelis_ListThreads", Kind: tc.kind, RawInput: map[string]any{"message": "original"},
				Meta: withDisplayMetaValues(map[string]any{"codex/mcp_tool": map[string]any{"server": tc.codexServer, "name": tc.codexName}}, map[string]any{displayMetaCollaborationKey: "ListThreads"}),
			}
			if tc.wireName != "" {
				update.Name = &tc.wireName
			}
			for _, method := range []string{UpdateToolCall, UpdateToolCallState} {
				update.SessionUpdate = method
				c.handleUpdate(mustMarshalRaw(SessionNotification{SessionID: "remote", Update: mustMarshalRaw(update)}))
				var decoded ToolCall
				if err := json.Unmarshal(mustMarshalRaw(got), &decoded); err != nil {
					t.Fatal(err)
				}
				display := displayMetaMapAt(displayMetaMapAt(decoded.Meta, displayMetaRootKey), displayMetaSectionKey)
				if value := mapString(display, displayMetaCollaborationKey); value != tc.want {
					t.Fatalf("%s collaboration display = %q, want %q", method, value, tc.want)
				}
				if stringValue(decoded.Name) != tc.wireName || decoded.Title != update.Title || decoded.Kind != tc.kind || decoded.RawInput.(map[string]any)["message"] != "original" {
					t.Fatalf("%s changed standard fields: %#v", method, decoded)
				}
			}
		})
	}
}

func TestCollaborationDisplayFollowsSparseACPToolUpdates(t *testing.T) {
	var got Update
	c := Client{cfg: Config{
		MCPGrant:   &testMCPGrant{},
		MCPServers: []acpsdk.McpServer{{Stdio: &acpsdk.McpServerStdio{Name: collaboration.MCPServerName}}},
		OnUpdate:   func(env UpdateEnvelope) { got = env.Update },
	}}

	start := json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"call","name":"mcp_caelis_ListThreads","kind":"other","status":"in_progress"}`)
	finish := json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"call","status":"failed","content":[{"type":"content","content":{"type":"text","text":"Permission rejected"}}]}`)
	replace := json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"call","name":"external-tool"}`)
	for _, step := range []struct {
		session string
		raw     json.RawMessage
		want    string
	}{
		{"original", start, "ListThreads"},
		{"different-session", finish, ""},
		{"original", finish, "ListThreads"},
		{"original", finish, ""},
		{"original", start, "ListThreads"},
		{"original", replace, ""},
		{"original", finish, ""},
	} {
		c.handleUpdate(mustMarshalRaw(SessionNotification{SessionID: step.session, Update: step.raw}))
		var wire ToolCall
		if err := json.Unmarshal(mustMarshalRaw(got), &wire); err != nil {
			t.Fatal(err)
		}
		display := displayMetaMapAt(displayMetaMapAt(wire.Meta, displayMetaRootKey), displayMetaSectionKey)
		if value := mapString(display, displayMetaCollaborationKey); value != step.want {
			t.Fatalf("Session %s, update %s: display = %q, want %q", step.session, step.raw, value, step.want)
		}
		if string(step.raw) == string(finish) && (wire.Name != nil || len(wire.Content) != 1) {
			t.Fatalf("sparse update changed standard wire fields: %#v", wire)
		}
	}
}
