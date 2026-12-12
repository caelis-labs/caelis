package acpagentbridge

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
)

func TestSpawnReplayReplacesStaleSuccessOnCancellation(t *testing.T) {
	for _, reason := range []string{"", "cancelled by parent"} {
		interrupted := "interrupted"
		event := &session.Event{
			Type: session.EventTypeToolResult,
			Tool: &session.EventTool{
				ID: "spawn-alpha", Name: "StartThread", Status: interrupted,
				Output: map[string]any{
					"state": "cancelled", "turn_id": "turn-1", "final_message": "stale completed final", "error": reason,
				},
			},
		}
		notification := normalizeSpawnReplay(event, eventstream.SessionNotification{
			SessionID: "session-1",
			Update: eventstream.ToolCallUpdate{
				SessionUpdate: eventstream.UpdateToolCallInfo, ToolCallID: "spawn-alpha", Status: &interrupted,
				RawOutput: event.Tool.Output,
				Content: []eventstream.ToolCallContent{{
					Type: "content", Content: eventstream.TextContent{Type: "text", Text: "stale completed final"},
				}},
				Meta: acpmeta.WithTerminalOutput(nil, "spawn-alpha", "stale completed final"),
			},
		})
		update := notification.Update.(eventstream.ToolCallUpdate)
		if update.Status == nil || *update.Status != eventstream.ToolStatusFailed || update.Meta != nil {
			t.Fatalf("cancelled replay = %#v, want failed without terminal metadata", update)
		}
		if reason == "" {
			if len(update.Content) != 0 {
				t.Fatalf("missing reason kept stale output: %#v", update.Content)
			}
			continue
		}
		if len(update.Content) != 1 {
			t.Fatalf("replayed failed content = %#v, want one standard result", update.Content)
		}
		if text, ok := update.Content[0].Content.(eventstream.TextContent); !ok || text.Text != reason {
			t.Fatalf("replayed failed content = %#v, want cancellation reason", update.Content)
		}
	}
}
