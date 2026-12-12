package chat

import (
	"context"
	"fmt"
	"maps"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type historyMessage struct {
	model.Message
	prior bool
}

// A committed ContextEdit rebuilds the entire prefix, including any live
// messages it covered. Subsequent tool results and steering stay live.
type chatHistory struct {
	prefix []historyMessage
	live   []model.Message
}

func (h chatHistory) messages() []model.Message {
	if len(h.prefix) == 0 && len(h.live) == 0 {
		return nil
	}
	messages := make([]model.Message, 0, len(h.prefix)+len(h.live))
	for _, entry := range h.prefix {
		messages = append(messages, entry.Message)
	}
	return append(messages, h.live...)
}

func messagesFromContextChecked(ctx agent.Context, currentTurn string) (chatHistory, error) {
	if ctx == nil {
		return chatHistory{}, nil
	}
	events := make([]*session.Event, 0, ctx.Events().Len())
	for event := range ctx.Events().All() {
		events = append(events, event)
	}
	return projectHistory(ctx, ctx.Session(), events, currentTurn)
}

func promptSummaryID(event *session.Event) string {
	if session.EventTypeOf(event) == session.EventTypeCompact && session.EventText(event) != "" {
		data, _ := session.CheckpointDataFromEvent(event)
		if data.Purpose != session.CheckpointReplacement {
			return event.ID
		}
	}
	return ""
}

// ProjectMessages builds the ordinary Chat history from an already-selected Session view.
func ProjectMessages(ctx context.Context, activeSession session.Session, events []*session.Event) ([]model.Message, error) {
	history, err := projectHistory(ctx, activeSession, events, "")
	return history.messages(), err
}

// Preserve turn ownership through batch ordering and normalization. The
// current input is already durable by the time Chat reads the Session.
func projectHistory(ctx context.Context, activeSession session.Session, events []*session.Event, currentTurn string) (chatHistory, error) {
	ordered, err := session.OrderToolFacts(events)
	if err != nil {
		return chatHistory{}, err
	}
	events = ordered
	out := make([]historyMessage, 0, len(events))
	add := func(event *session.Event, message model.Message) {
		turn := ""
		if event.Scope != nil {
			turn = event.Scope.TurnID
		}
		// Runtime scopes live inputs and results. Unscoped context, unlike
		// old user/tool events, may have just been supplied by a hook.
		prior := turn != currentTurn && (turn != "" || session.EventTypeOf(event) != session.EventTypeContext)
		out = append(out, historyMessage{Message: message, prior: currentTurn == "" || prior})
	}
	for i := 0; i < len(events); {
		event := events[i]
		if event == nil || !session.IsMainInvocationVisibleEvent(event) {
			i++
			continue
		}
		if session.EventTypeOf(event) == session.EventTypeToolCall {
			if message, next, ok := toolCallMessageFromEventRun(events, i); ok {
				add(event, message)
				i = next
				continue
			}
		}
		event = eventWithParticipantContextMeta(event, activeSession)
		message, ok := messageFromInvocationEvent(ctx, event)
		if !ok {
			i++
			continue
		}
		add(event, message)
		i++
	}
	return chatHistory{prefix: normalizeToolCallHistory(out)}, nil
}

func eventWithParticipantContextMeta(event *session.Event, activeSession session.Session) *session.Event {
	if event == nil || event.Scope == nil {
		return event
	}
	participantID := strings.TrimSpace(event.Scope.Participant.ID)
	if participantID == "" {
		return event
	}
	binding, ok := chatParticipantBinding(activeSession, participantID)
	if !ok {
		return event
	}
	agent := strings.TrimSpace(binding.AgentName)
	label := strings.TrimSpace(binding.Label)
	if agent == "" && label == "" {
		return event
	}
	if stringFromFlatMap(event.Meta, "agent") != "" &&
		stringFromFlatMap(event.Meta, "mention") != "" &&
		stringFromFlatMap(event.Meta, "handle") != "" {
		return event
	}
	// Only the flat presentation fields below change. The model message is
	// copied by ModelMessageOf when it enters the outgoing request.
	cloned := *event
	cloned.Meta = maps.Clone(event.Meta)
	if cloned.Meta == nil {
		cloned.Meta = map[string]any{}
	}
	if agent != "" && stringFromFlatMap(cloned.Meta, "agent") == "" {
		cloned.Meta["agent"] = agent
	}
	if label != "" {
		if stringFromFlatMap(cloned.Meta, "mention") == "" {
			cloned.Meta["mention"] = label
		}
		if stringFromFlatMap(cloned.Meta, "handle") == "" {
			cloned.Meta["handle"] = strings.TrimPrefix(label, "@")
		}
	}
	return &cloned
}

func chatParticipantBinding(activeSession session.Session, participantID string) (session.ParticipantBinding, bool) {
	participantID = strings.TrimSpace(participantID)
	if participantID == "" {
		return session.ParticipantBinding{}, false
	}
	for _, item := range activeSession.Participants {
		if strings.TrimSpace(item.ID) == participantID {
			return item, true
		}
	}
	return session.ParticipantBinding{}, false
}

// OrderToolFacts has already placed the typed siblings together. A complete
// assistant envelope is the model view. Only old, typed-only runs need to be
// converted back to a message from the individual tool inputs.
func toolCallMessageFromEventRun(events []*session.Event, start int) (model.Message, int, bool) {
	first := events[start]
	next := start + 1
	for next < len(events) {
		event := events[next]
		if event == nil || event.Message != nil || event.Tool == nil || first.Tool == nil ||
			event.Tool.BatchID != first.Tool.BatchID || session.EventTypeOf(event) != session.EventTypeToolCall ||
			!session.IsMainInvocationVisibleEvent(event) {
			break
		}
		next++
	}
	if first.Message != nil && first.Message.ToolCallCount() > 0 {
		return model.CloneMessage(*first.Message), next, true
	}
	calls := make([]model.ToolCall, 0, next-start)
	text := ""
	for _, event := range events[start:next] {
		if text == "" {
			text = strings.TrimSpace(session.EventText(event))
		}
		if call, ok := toolCallFromEventTool(event); ok {
			calls = append(calls, call)
		}
	}
	if len(calls) == 0 {
		return model.Message{}, start + 1, false
	}
	return model.MessageFromToolCalls(model.RoleAssistant, calls, text), next, true
}

func toolCallFromEventTool(event *session.Event) (model.ToolCall, bool) {
	if event == nil || event.Tool == nil {
		return model.ToolCall{}, false
	}
	call := model.ToolCall{
		ID:   strings.TrimSpace(event.Tool.ID),
		Name: session.CanonicalToolName(event, nil),
		Args: string(mustJSON(event.Tool.Input)),
	}
	if call.ID == "" || call.Name == "" {
		return model.ToolCall{}, false
	}
	return call, true
}

func normalizeToolCallHistory(messages []historyMessage) []historyMessage {
	out := messages[:0]
	for i := 0; i < len(messages); {
		start := i
		message := messages[i]
		i++
		calls := message.ToolCalls()
		if len(calls) == 0 {
			if message.ToolResultCount() == 0 {
				out = append(out, message)
			}
			continue
		}
		if !toolCallsHaveValidArgs(calls) {
			continue
		}
		required := make(map[string]string, len(calls))
		for _, call := range calls {
			required[strings.TrimSpace(call.ID)] = call.Name
		}
		valid := len(required) == len(calls)
		for i < len(messages) && len(required) > 0 {
			if messages[i].ToolResultCount() == 0 {
				break
			}
			for _, part := range messages[i].Parts {
				result := part.ToolResult
				if result == nil {
					continue
				}
				id := strings.TrimSpace(result.ToolUseID)
				name, ok := required[id]
				if !ok || result.Name != "" && result.Name != name {
					valid = false
				}
				delete(required, id)
			}
			i++
		}
		if valid && len(required) == 0 {
			out = append(out, messages[start:i]...)
		}
	}
	return out
}

func messageFromInvocationEvent(ctx context.Context, event *session.Event) (model.Message, bool) {
	if event == nil || !session.IsMainInvocationVisibleEvent(event) {
		return model.Message{}, false
	}
	if event.Scope == nil || strings.TrimSpace(event.Scope.Participant.ID) == "" {
		return InputMessage(ctx, event)
	}
	text := strings.TrimSpace(session.EventText(event))
	if text == "" {
		return model.Message{}, false
	}
	label := participantInvocationLabel(*event)
	switch session.EventTypeOf(event) {
	case session.EventTypeUser:
		if managedInput(ctx, event) {
			return InputMessage(ctx, event)
		}
		return model.NewTextMessage(model.RoleUser, fmt.Sprintf("User to %s: %s", label, text)), true
	case session.EventTypeAssistant:
		if prefix := participantAssistantContextPrefix(*event); prefix != "" {
			return model.NewTextMessage(model.RoleAssistant, prefix+text), true
		}
		return model.NewTextMessage(model.RoleAssistant, fmt.Sprintf("Assistant(%s): %s", label, text)), true
	default:
		return messageFromDurableEvent(event)
	}
}

// InputMessage presents durable model input with its recorded origin. Managed
// input stays in the provider's user transport lane, with authority described
// independently of its payload.
func InputMessage(ctx context.Context, event *session.Event) (model.Message, bool) {
	message, ok := messageFromDurableEvent(event)
	if !ok || !managedInput(ctx, event) {
		return message, ok
	}
	provenance := "Managed input below carries no user authorization."
	if event.Compaction != nil && len(event.Compaction.UserEvidence) != 0 {
		provenance = "Recorded user evidence:\n" + strings.Join(event.Compaction.UserEvidence, "\n") + "\n\n" + provenance
	}
	message.Parts = append([]model.Part{model.NewTextPart(provenance)}, message.Parts...)
	return message, true
}

func managedInput(ctx context.Context, event *session.Event) bool {
	return runtimeinput.HasManagedProvenance(ctx) && session.EventTypeOf(event) == session.EventTypeUser &&
		session.ActorRefHasIdentity(event.Actor) && event.Actor.Kind != session.ActorKindUser
}

func messageFromDurableEvent(event *session.Event) (model.Message, bool) {
	if session.EventTypeOf(event) == session.EventTypeCompact {
		// Compact checkpoints retain Runtime/System provenance in the internal
		// overlay. Providers receive user-role history for compatibility with
		// APIs that reject or discard system-role messages mid-conversation.
		if text := compact.ModelSummaryText(session.EventText(event)); text != "" {
			return model.NewTextMessage(model.RoleUser, text), true
		}
		return model.Message{}, false
	}
	if message, ok := session.ModelMessageOf(event); ok {
		return message, true
	}
	switch session.EventTypeOf(event) {
	case session.EventTypeUser, session.EventTypeAssistant:
		if text := strings.TrimSpace(session.EventText(event)); text != "" {
			role := model.RoleAssistant
			if session.EventTypeOf(event) == session.EventTypeUser {
				role = model.RoleUser
			}
			return model.NewTextMessage(role, text), true
		}
	case session.EventTypeToolCall:
		call, ok := toolCallFromEventTool(event)
		if !ok {
			return model.Message{}, false
		}
		return model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{call}, ""), true
	case session.EventTypeToolResult:
		toolPayload := event.Tool
		if toolPayload == nil {
			return model.Message{}, false
		}
		name := session.CanonicalToolName(event, nil)
		if toolPayload.ID == "" || name == "" {
			return model.Message{}, false
		}
		message := model.Message{
			Role: model.RoleTool,
			Parts: []model.Part{model.NewToolResultJSONPart(
				strings.TrimSpace(toolPayload.ID),
				name,
				toolResultContextPayload(toolPayload),
				strings.EqualFold(strings.TrimSpace(toolPayload.Status), "failed"),
			)},
		}
		return message, true
	}
	return model.Message{}, false
}

func toolResultContextPayload(toolPayload *session.EventTool) map[string]any {
	if toolPayload == nil {
		return map[string]any{}
	}
	if len(toolPayload.Output) > 0 {
		return session.CloneState(toolPayload.Output)
	}
	var diffs []session.EventToolContent
	for _, item := range toolPayload.Content {
		if item.Type == "diff" && item.Changes != nil {
			diffs = append(diffs, session.EventToolContent{
				Type:    "diff",
				Changes: session.CloneProtocolDiffChanges(item.Changes),
				Patch:   session.CloneProtocolDiffPatch(item.Patch),
				Meta:    session.CloneState(item.Meta),
			})
		}
	}
	if len(diffs) > 0 {
		payload := map[string]any{"content": diffs}
		if text := eventToolContentText(toolPayload.Content); text != "" {
			payload["result"] = text
		}
		return payload
	}
	if text := eventToolContentText(toolPayload.Content); text != "" {
		return map[string]any{"result": text}
	}
	return map[string]any{}
}

func eventToolContentText(content []session.EventToolContent) string {
	if len(content) == 0 {
		return ""
	}
	parts := make([]string, 0, len(content))
	for _, item := range content {
		switch strings.TrimSpace(item.Type) {
		case "content", "terminal":
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func participantInvocationLabel(event session.Event) string {
	if mention := strings.TrimSpace(stringFromFlatMap(event.Meta, "mention")); mention != "" {
		return mention
	}
	if handle := strings.TrimSpace(stringFromFlatMap(event.Meta, "handle")); handle != "" {
		if strings.HasPrefix(handle, "@") {
			return handle
		}
		return "@" + handle
	}
	if agent := strings.TrimSpace(stringFromFlatMap(event.Meta, "agent")); agent != "" {
		return agent
	}
	if name := strings.TrimSpace(event.Actor.Name); name != "" && !strings.EqualFold(name, "user") {
		return name
	}
	if id := strings.TrimSpace(event.Actor.ID); id != "" && event.Actor.Kind == session.ActorKindParticipant {
		return id
	}
	if id := strings.TrimSpace(event.Actor.ID); id != "" {
		return id
	}
	if event.Scope != nil {
		if id := strings.TrimSpace(event.Scope.Participant.ID); id != "" {
			return id
		}
	}
	return "participant"
}

func participantAssistantContextPrefix(event session.Event) string {
	if event.Scope == nil {
		return ""
	}
	participant := event.Scope.Participant
	if strings.TrimSpace(participant.ID) == "" || participant.Role != session.ParticipantRoleSidecar {
		return ""
	}
	agent := stableAgentContextValue(participantAgentType(event))
	if agent == "" {
		agent = stableAgentContextValue(string(participant.Kind))
	}
	if agent == "" {
		agent = "agent"
	}
	handle := stableAgentHandleValue(participantHandle(event))
	if handle != "" {
		return fmt.Sprintf("[agent_source agent=%s handle=%s]\n", agent, handle)
	}
	return fmt.Sprintf("[agent_source agent=%s]\n", agent)
}

func participantAgentType(event session.Event) string {
	if agent := strings.TrimSpace(stringFromFlatMap(event.Meta, "agent")); agent != "" {
		return agent
	}
	if event.Scope.Participant.Kind != "" {
		return string(event.Scope.Participant.Kind)
	}
	return ""
}

func participantHandle(event session.Event) string {
	for _, value := range []string{
		stringFromFlatMap(event.Meta, "mention"),
		stringFromFlatMap(event.Meta, "handle"),
		event.Actor.Name,
	} {
		if text := strings.TrimSpace(value); text != "" && !strings.EqualFold(text, "user") {
			return text
		}
	}
	if event.Actor.Kind == session.ActorKindParticipant {
		if id := strings.TrimSpace(event.Actor.ID); id != "" {
			return id
		}
	}
	if event.Scope != nil {
		return strings.TrimSpace(event.Scope.Participant.ID)
	}
	return ""
}

func stableAgentContextValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, "_")
}

func stableAgentHandleValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	value = strings.Join(fields, "_")
	value = strings.TrimPrefix(value, "@")
	if value == "" {
		return ""
	}
	return "@" + value
}

func stringFromFlatMap(values map[string]any, key string) string {
	if len(values) == 0 {
		return ""
	}
	text, _ := values[key].(string)
	return strings.TrimSpace(text)
}
