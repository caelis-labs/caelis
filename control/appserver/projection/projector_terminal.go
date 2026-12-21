package projection

import (
	"encoding/json"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/internal/eventmeta"
)

func terminalTextContent(content any) string {
	switch typed := content.(type) {
	case nil:
		return ""
	case eventstream.TextContent:
		if strings.EqualFold(strings.TrimSpace(typed.Type), "text") {
			return typed.Text
		}
		return ""
	case map[string]any:
		if typ, _ := typed["type"].(string); !strings.EqualFold(strings.TrimSpace(typ), "text") {
			return ""
		}
		text, _ := typed["text"].(string)
		return text
	case json.RawMessage:
		if len(typed) == 0 {
			return ""
		}
		var decoded eventstream.TextContent
		if err := json.Unmarshal(typed, &decoded); err == nil && strings.EqualFold(strings.TrimSpace(decoded.Type), "text") {
			return decoded.Text
		}
		var generic any
		if err := json.Unmarshal(typed, &generic); err != nil {
			return ""
		}
		return terminalTextContent(generic)
	default:
		raw, err := json.Marshal(typed)
		if err != nil || len(raw) == 0 {
			return ""
		}
		var decoded eventstream.TextContent
		if err := json.Unmarshal(raw, &decoded); err == nil && strings.EqualFold(strings.TrimSpace(decoded.Type), "text") {
			return decoded.Text
		}
		return ""
	}
}

func withDisplayTerminal(call eventstream.ToolCall, name string, args map[string]any) eventstream.ToolCall {
	call.Meta = acpMetaWithToolName(call.Meta, name)
	terminalID, ok := projectedDisplayTerminalID(call.ToolCallID, name)
	if !ok {
		return call
	}
	call.Meta = eventmeta.WithTerminalInfo(call.Meta, terminalID)
	call.Meta, call.Content = terminalExtensionMetaFromContent(call.Meta, terminalID, call.Content)
	return call
}

func withDisplayTerminalUpdate(update eventstream.ToolCallUpdate, toolCallID string, name string) eventstream.ToolCallUpdate {
	update.Meta = acpMetaWithToolName(update.Meta, name)
	terminalID, ok := projectedDisplayTerminalID(toolCallID, name)
	if !ok || strings.TrimSpace(terminalID) == "" {
		return update
	}
	update.Meta = eventmeta.WithTerminalInfo(update.Meta, terminalID)
	// tool_call_update is a sparse ACP patch. A missing content field retains
	// the collection installed by tool_call; do not manufacture a terminal-only
	// collection because an explicitly present collection replaces prior output.
	if len(update.Content) > 0 {
		update.Meta, update.Content = terminalExtensionMetaFromContent(update.Meta, terminalID, update.Content)
	}
	if updateStatusFinal(update.Status) {
		update.Meta = eventmeta.WithTerminalExit(update.Meta, terminalID, terminalExitCode(update.RawOutput), nil)
	}
	return update
}

// withRuntimeCommandObservation converts Runtime's exact task observation into
// the canonical terminal display extension at the Control projection boundary.
// Surfaces then consume the same terminal_output shape for both TaskStream
// frames and the first task-backed RunCommand observation.
func withRuntimeCommandObservation(update eventstream.ToolCallUpdate, meta map[string]any, name string) eventstream.ToolCallUpdate {
	profile, known := projectedBuiltinToolProfile(strings.TrimSpace(name))
	if !known || profile.result != projectedResultCommand || !trustedRuntimeTaskResult(meta) {
		return update
	}
	taskMeta := eventmeta.RuntimeSection(meta, eventmeta.RuntimeTask)
	delta, start, end := exactRuntimeCommandDelta(taskMeta)
	output, hasOutput := eventmeta.TerminalOutput(update.Meta)
	if hasOutput && output.Data != delta {
		return update
	}
	truncated, _ := taskMeta[eventmeta.RuntimeOutputWindowTruncated].(bool)
	if delta == "" {
		if raw, _ := taskMeta[eventmeta.RuntimeOutputDelta].(string); raw != "" || truncated {
			// Older snapshots could truncate a delta without advancing its start
			// cursor. Their bytes cannot represent the claimed range.
			update.Meta = eventmeta.WithoutRuntimeSectionKeys(update.Meta, eventmeta.RuntimeTask, eventmeta.RuntimeOutputDelta)
			update.Meta = eventmeta.WithRuntimeSection(update.Meta, eventmeta.RuntimeTask, map[string]any{
				eventmeta.RuntimeOutputWindowTruncated: true,
			})
		}
		return update
	}
	terminalID := strings.TrimSpace(update.ToolCallID)
	if info, ok := eventmeta.TerminalInfo(update.Meta); ok {
		terminalID = info.TerminalID
	}
	rangeMeta := map[string]any{eventmeta.RuntimeOutputStart: start, eventmeta.RuntimeOutputCursor: end}
	if truncated {
		rangeMeta[eventmeta.RuntimeOutputWindowTruncated] = true
	}
	update.Meta = eventmeta.WithoutRuntimeSectionKeys(update.Meta, eventmeta.RuntimeTask, eventmeta.RuntimeOutputDelta)
	update.Meta = eventmeta.WithRuntimeSection(update.Meta, eventmeta.RuntimeTask, rangeMeta)
	if !hasOutput {
		update.Meta = eventmeta.WithTerminalOutput(update.Meta, terminalID, delta)
	}
	return update
}

func exactRuntimeCommandDelta(taskMeta map[string]any) (string, int64, int64) {
	delta, _ := taskMeta[eventmeta.RuntimeOutputDelta].(string)
	start, hasStart := eventmeta.Int64(taskMeta, eventmeta.RuntimeOutputStart)
	end, hasEnd := eventmeta.Int64(taskMeta, eventmeta.RuntimeOutputCursor)
	if !hasStart || !hasEnd || start < 0 || end < start || end-start != int64(len(delta)) {
		return "", 0, 0
	}
	return delta, start, end
}

// Keep terminal bytes in the normalized update alone so one recovery window
// fits in a Session feed record even when JSON escaping expands its bytes.
func withoutDuplicateCommandObservation(meta, updateMeta map[string]any) map[string]any {
	output, ok := eventmeta.TerminalOutput(updateMeta)
	if !ok || !trustedRuntimeTaskResult(meta) {
		return meta
	}
	taskMeta := eventmeta.RuntimeSection(meta, eventmeta.RuntimeTask)
	delta, _, _ := exactRuntimeCommandDelta(taskMeta)
	if delta == "" || output.Data != delta {
		return meta
	}
	meta = eventmeta.WithoutRuntimeSectionKeys(meta, eventmeta.RuntimeTask, eventmeta.RuntimeOutputDelta)
	if outer, ok := eventmeta.TerminalOutput(meta); ok && outer == output {
		meta = eventmeta.WithoutTerminalOutput(meta)
	}
	return meta
}

func taskBackedRunningCommandUpdate(name string, status string, meta map[string]any) bool {
	profile, known := projectedBuiltinToolProfile(strings.TrimSpace(name))
	if !known || profile.result != projectedResultCommand || projectedToolStatusFinal(status, false) ||
		!trustedRuntimeTaskResult(meta) {
		return false
	}
	taskMeta := eventmeta.RuntimeSection(meta, eventmeta.RuntimeTask)
	taskID, _ := taskMeta["task_id"].(string)
	terminalID, _ := taskMeta[eventmeta.RuntimeTaskTerminalID].(string)
	return strings.TrimSpace(taskID) != "" || strings.TrimSpace(terminalID) != ""
}

func trustedRuntimeTaskResult(meta map[string]any) bool {
	binding := eventmeta.RuntimeSection(meta, "binding")
	trusted, _ := binding["task_result"].(bool)
	return trusted
}

func terminalExtensionMetaFromContent(meta map[string]any, terminalID string, content []eventstream.ToolCallContent) (map[string]any, []eventstream.ToolCallContent) {
	terminalID = strings.TrimSpace(terminalID)
	if terminalID == "" {
		return meta, content
	}
	if len(content) == 0 {
		return eventmeta.WithTerminalInfo(meta, terminalID), []eventstream.ToolCallContent{terminalAnchorContent(terminalID)}
	}
	out := make([]eventstream.ToolCallContent, 0, len(content))
	var text strings.Builder
	for _, item := range content {
		if !strings.EqualFold(strings.TrimSpace(item.Type), "terminal") {
			out = append(out, item)
			continue
		}
		if id := strings.TrimSpace(item.TerminalID); id != "" {
			terminalID = id
		}
		if part := terminalTextContent(item.Content); part != "" {
			text.WriteString(part)
		}
	}
	if terminalID == "" {
		return meta, out
	}
	meta = eventmeta.WithTerminalInfo(meta, terminalID)
	if text.Len() > 0 {
		meta = eventmeta.WithTerminalOutput(meta, terminalID, text.String())
	}
	out = append(out, terminalAnchorContent(terminalID))
	return meta, out
}

func terminalAnchorContent(terminalID string) eventstream.ToolCallContent {
	return eventstream.ToolCallContent{
		Type:       "terminal",
		TerminalID: strings.TrimSpace(terminalID),
	}
}

func updateStatusFinal(status *string) bool {
	if status == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*status)) {
	case eventstream.ToolStatusCompleted, eventstream.ToolStatusFailed, "interrupted", "cancelled", "canceled", "terminated", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func terminalExitCode(raw any) *int {
	values, ok := raw.(map[string]any)
	if !ok || len(values) == 0 {
		return nil
	}
	switch typed := values["exit_code"].(type) {
	case int:
		code := typed
		return &code
	case int64:
		code := int(typed)
		return &code
	case float64:
		code := int(typed)
		return &code
	default:
		return nil
	}
}

func protocolToolNameForUpdate(event *session.Event, update *session.ProtocolUpdate) string {
	if name := protocolCanonicalEventToolName(event, update); name != "" {
		return name
	}
	if update != nil && update.Name != nil {
		return strings.TrimSpace(*update.Name)
	}
	var updateMeta map[string]any
	var eventMeta map[string]any
	var legacyKind string
	if event != nil {
		eventMeta = event.Meta
	}
	if update != nil {
		updateMeta = update.Meta
		legacyKind = update.Kind
	}
	// Standard ACP kind and title are presentation fields, not exact tool
	// identity. Canonical Runtime facts and standard names win over maintained
	// display extensions. Historical internal updates that put
	// a non-standard exact Definition.Name in Kind retain that compatibility.
	candidates := []string{
		protocolToolNameFromMeta(updateMeta),
		protocolToolNameFromMeta(eventMeta),
		protocolToolNameFromLegacyKind(legacyKind),
	}
	for _, candidate := range candidates {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			return candidate
		}
	}
	return ""
}

// protocolCanonicalEventToolName reads only the canonical durable tool
// payload. Protocol names and legacy display hints have their own positions
// in protocolToolNameForUpdate.
func protocolCanonicalEventToolName(event *session.Event, update *session.ProtocolUpdate) string {
	if event == nil {
		return ""
	}
	if event.Tool != nil {
		if name := strings.TrimSpace(event.Tool.Name); name != "" {
			return name
		}
	}
	if event.Message == nil {
		return ""
	}
	callID := ""
	if update != nil {
		callID = update.ToolCallID
	}
	if callID == "" && event.Tool != nil {
		callID = event.Tool.ID
	}
	calls := event.Message.ToolCalls()
	if callID != "" {
		for _, call := range calls {
			if call.ID == callID {
				return strings.TrimSpace(call.Name)
			}
		}
		return ""
	}
	if len(calls) == 1 {
		return strings.TrimSpace(calls[0].Name)
	}
	return ""
}

func protocolToolNameFromMeta(meta map[string]any) string {
	return strings.TrimSpace(eventmeta.String(
		meta,
		eventmeta.Root,
		eventmeta.Runtime,
		eventmeta.RuntimeTool,
		eventmeta.RuntimeToolName,
	))
}

func protocolToolNameFromLegacyKind(kind string) string {
	kind = strings.TrimSpace(kind)
	switch strings.ToLower(kind) {
	case "", eventstream.ToolKindRead, eventstream.ToolKindEdit, eventstream.ToolKindDelete, eventstream.ToolKindMove,
		eventstream.ToolKindSearch, eventstream.ToolKindExecute, eventstream.ToolKindThink, eventstream.ToolKindFetch,
		eventstream.ToolKindSwitch, eventstream.ToolKindOther:
		return ""
	default:
		return kind
	}
}
