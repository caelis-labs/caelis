package chat

import (
	"fmt"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// A model can reuse call IDs in later turns. Each batch has one complete
// assistant message, typed siblings and independently settled results.
func BenchmarkProjectToolHistory(b *testing.B) {
	for _, tc := range []struct {
		name         string
		turns, width int
		legacy       bool
	}{
		{"ordinary", 100, 2, false},
		{"wide", 4, 64, false},
		{"legacy", 256, 2, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var events []*session.Event
			for n := range tc.turns {
				turn := fmt.Sprintf("turn-%d", n)
				calls := make([]model.ToolCall, tc.width)
				for i := range calls {
					calls[i] = model.ToolCall{ID: fmt.Sprint(i), Name: "Read", Args: `{"path":"README.md","limit":100}`}
				}
				message := model.MessageFromToolCalls(model.RoleAssistant, calls, "")
				batch := modelToolCallEvents(message, nil, turn, nil)
				events = append(events, batch...)
				for i := len(batch) - 1; i >= 0; i-- {
					call := batch[i]
					call.Scope = &session.EventScope{TurnID: turn}
					if !tc.legacy {
						call.Tool.Execution = tool.InvocationContext{SessionID: "session", TurnID: turn, ItemID: fmt.Sprint(i)}
					}
					result := model.NewMessage(model.RoleTool, model.NewToolResultJSONPart(call.Tool.ID, call.Tool.Name, map[string]any{"text": "content"}, false))
					events = append(events, &session.Event{Type: session.EventTypeToolResult, Scope: call.Scope, Message: &result,
						Tool: &session.EventTool{ID: call.Tool.ID, Name: call.Tool.Name, Execution: call.Tool.Execution}})
				}
			}
			for i, event := range events {
				event.Seq, event.ID = uint64(i+1), fmt.Sprintf("event-%d", i)
			}
			for b.Loop() {
				messages, err := ProjectMessages(b.Context(), session.Session{}, events)
				if err != nil || len(messages) != tc.turns*(tc.width+1) {
					b.Fatalf("projected %d messages, %v", len(messages), err)
				}
			}
		})
	}
}
