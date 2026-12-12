package acpagentbridge

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/projection"
	"github.com/caelis-labs/caelis/control/display"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
)

// normalizeSpawnReplay normalizes canonical parent Spawn results from durable
// Session history into standard ACP tool-result content. It never derives a
// parent result from a Task read or wait observation.
func normalizeSpawnReplay(
	event *session.Event,
	notification eventstream.SessionNotification,
) eventstream.SessionNotification {
	update, ok := notification.Update.(eventstream.ToolCallUpdate)
	if !ok || update.Status == nil || !sessionEventOwnsSpawnCall(event, update.ToolCallID) {
		return notification
	}
	status := strings.ToLower(strings.TrimSpace(*update.Status))
	if !acpToolStatusFinalString(status) && status != "unknown_outcome" {
		return notification
	}
	if status != eventstream.ToolStatusCompleted {
		status = eventstream.ToolStatusFailed
	}
	rawOutput := session.NormalizeProtocolRawMap(update.RawOutput)
	status = spawnToolStatus(display.MapString(rawOutput, "state"), status)
	update.Status = &status
	text := spawnReplayResultText(status, rawOutput)
	if strings.TrimSpace(text) == "" && status != eventstream.ToolStatusFailed {
		if output, ok := acpmeta.ReadTerminalOutput(update.Meta); ok {
			text = output.Data
		}
	}

	meta := acpmeta.WithoutTerminalOutput(update.Meta)
	delete(meta, acpmeta.TerminalInfoKey)
	delete(meta, acpmeta.TerminalExitKey)
	if len(meta) == 0 {
		meta = nil
	}
	update.Meta = meta

	content := make([]eventstream.ToolCallContent, 0, len(update.Content)+1)
	hasResult := false
	for _, item := range update.Content {
		if strings.EqualFold(strings.TrimSpace(item.Type), "terminal") {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(item.Type), "content") {
			if status == eventstream.ToolStatusFailed {
				continue
			}
			hasResult = true
		}
		content = append(content, item)
	}
	if !hasResult && strings.TrimSpace(text) != "" {
		content = append(content, eventstream.ToolCallContent{
			Type:    "content",
			Content: eventstream.TextContent{Type: "text", Text: text},
		})
	}
	update.Content = content
	notification.Update = update
	return notification
}

func spawnReplayResultText(status string, rawOutput map[string]any) string {
	if status == eventstream.ToolStatusFailed {
		for _, key := range []string{"error", "reason"} {
			if text := display.MapString(rawOutput, key); strings.TrimSpace(text) != "" {
				return text
			}
		}
		return ""
	}
	return projection.SubagentTaskFinalText(display.MapString(rawOutput, "state"), rawOutput)
}

func sessionEventOwnsSpawnCall(event *session.Event, toolCallID string) bool {
	toolCallID = strings.TrimSpace(toolCallID)
	if event == nil || toolCallID == "" {
		return false
	}
	if event.Tool != nil && strings.TrimSpace(event.Tool.ID) == toolCallID &&
		event.Tool.Name == names.StartThread {
		return true
	}
	message := event.Message
	if message == nil {
		if projected, ok := session.ModelMessageOf(event); ok {
			message = &projected
		}
	}
	if message == nil {
		return false
	}
	for _, call := range message.ToolCalls() {
		if strings.TrimSpace(call.ID) == toolCallID && call.Name == names.StartThread {
			return true
		}
	}
	response := message.ToolResponse()
	return response != nil && strings.TrimSpace(response.ID) == toolCallID &&
		response.Name == names.StartThread
}
