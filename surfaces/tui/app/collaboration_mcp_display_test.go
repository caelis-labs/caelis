package tuiapp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestCollaborationMCPRendersNativeLifecycleLiveAndReplay(t *testing.T) {
	tool := func(id, name, collaboration, status string, input map[string]any, output string) eventstream.Envelope {
		update := eventstream.ToolCall{SessionUpdate: eventstream.UpdateToolCall, ToolCallID: id,
			Name: &name, Title: "Run " + name, Kind: eventstream.ToolKindOther, Status: status, RawInput: input}
		if collaboration != "" {
			update.Meta = map[string]any{"caelis": map[string]any{"display": map[string]any{"collaboration_tool": collaboration}}}
		}
		if output != "" {
			update.Content = []eventstream.ToolCallContent{{Type: "content", Content: eventstream.TextContent{Type: "text", Text: output}}}
		}
		return eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "session-1",
			TurnID: "turn-1", Scope: eventstream.ScopeMain, Update: update}
	}
	// The ingress-resolved display hint is the only identity on a sparse
	// ACP patch. Live delivery and retained history both carry it.
	patch := func(id, toolName, status, output string) eventstream.Envelope {
		meta := map[string]any{"caelis": map[string]any{"display": map[string]any{"collaboration_tool": toolName}}}
		return eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "session-1", TurnID: "turn-1", Scope: eventstream.ScopeMain,
			Update: eventstream.ToolCallUpdate{SessionUpdate: eventstream.UpdateToolCallInfo, ToolCallID: id, Status: &status, Meta: meta,
				Content: []eventstream.ToolCallContent{{Type: "content", Content: eventstream.TextContent{Type: "text", Text: output}}}}}
	}
	events := []eventstream.Envelope{
		tool("list-1", "mcp_caelis_ListThreads", "ListThreads", "in_progress", nil, ""),
		patch("list-1", "ListThreads", "completed", `[{"handle":"parent"}]`),
		tool("spawn-1", "mcp_caelis_StartThread", "StartThread", "in_progress",
			map[string]any{"agent": "breeze", "handle": "leaf", "prompt": "Say hello"}, ""),
		tool("spawn-1", "mcp_caelis_StartThread", "StartThread", "completed",
			map[string]any{"agent": "breeze", "handle": "leaf", "prompt": "Say hello"}, `{"handle":"leaf","status":"running"}`),
		tool("native-spawn", "StartThread", "", "completed",
			map[string]any{"agent": "breeze", "handle": "leaf", "prompt": "Say hello"}, `{"handle":"leaf","status":"running"}`),
		tool("spawn-failed", "mcp_caelis_StartThread", "StartThread", "failed", nil, "Spawn was blocked upstream"),
		tool("send-1", "mcp_caelis_SendMessage", "SendMessage", "completed",
			map[string]any{"to": "leaf", "message": "A note from parent"}, `{"id":"sent-1","status":"queued","messages":[]}`),
		tool("list-failed", "mcp_caelis_ListThreads", "ListThreads", "in_progress", nil, ""),
		patch("list-failed", "ListThreads", "failed", "Permission rejected"),
		tool("legacy", "mcp_caelis-collaboration_ListThreads", "", "failed", nil, "Legacy diagnosis"),
		tool("other", "mcp_other_SendMessage", "", "completed", map[string]any{"to": "leaf", "message": "Third-party text"}, ""),
	}
	for _, replay := range []bool{false, true} {
		name := "live"
		if replay {
			name = "replay"
		}
		t.Run(name, func(t *testing.T) {
			model := NewModel(Config{NoColor: true, NoAnimation: true})
			model.currentSessionID = "session-1"
			model.width, model.height = 120, 40
			for _, env := range events {
				if !replay {
					model = applyACPEnvelopeForTest(t, model, env)
					continue
				}
				encoded, err := json.Marshal(env)
				if err != nil {
					t.Fatal(err)
				}
				var restored eventstream.Envelope
				if err := json.Unmarshal(encoded, &restored); err != nil {
					t.Fatal(err)
				}
				for _, event := range projectResumeReplayEvents([]eventstream.Envelope{restored}) {
					model = applyTranscriptEventForTest(t, model, event)
				}
			}
			model.syncViewportContent()
			plain := strings.Join(model.viewportPlainLines, "\n")
			for _, want := range []string{"Spawned leaf[breeze]", "@leaf", "A note from parent", "• ListThreads ", "Permission rejected", "• mcp_caelis_StartThread ", "Spawn was blocked upstream",
				"• mcp_caelis-collaboration_ListThreads", "Legacy diagnosis", "mcp_other_SendMessage", "Third-party text"} {
				if strings.Count(plain, want) != 1 {
					t.Fatalf("missing or repeated %q in %s frame:\n%s", want, name, plain)
				}
			}
			for _, unwanted := range []string{`[{"handle":"parent"}]`, "mcp_caelis_SendMessage", "@leaf: Third-party text"} {
				if strings.Contains(plain, unwanted) {
					t.Fatalf("unexpected %q in %s frame:\n%s", unwanted, name, plain)
				}
			}
			t.Logf("%s frame:\n%s", name, plain)
		})
	}
}
