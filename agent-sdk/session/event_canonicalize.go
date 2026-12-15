package session

import "strings"

func ensureProtocolText(event *Event) {
	if event == nil {
		return
	}
	text := runtimeText(event)
	if text == "" {
		return
	}
	updateType := ""
	switch EventTypeOf(event) {
	case EventTypeUser:
		updateType = string(ProtocolUpdateTypeUserMessage)
	case EventTypeAssistant:
		updateType = ProtocolSessionUpdateType(event)
		if updateType == "" {
			updateType = string(ProtocolUpdateTypeAgentMessage)
		}
	case EventTypeToolCall:
		updateType = string(ProtocolUpdateTypeToolCall)
	case EventTypeCompact:
		if event.Protocol == nil {
			event.Protocol = &EventProtocol{Method: ProtocolMethodContextCheckpoint}
		}
		updateType = "compact"
	default:
		return
	}
	if event.Protocol == nil {
		event.Protocol = &EventProtocol{}
	}
	protocol := CloneEventProtocol(*event.Protocol)
	if protocol.Update == nil {
		protocol.Update = &ProtocolUpdate{}
	}
	if protocol.Update.SessionUpdate == "" {
		protocol.Update.SessionUpdate = updateType
	}
	if protocol.Update.MessageID == "" && protocolUpdateCarriesMessageIdentity(protocol.Update) {
		protocol.Update.MessageID = event.MessageID
	}
	if protocol.Update.Content == nil {
		protocol.Update.Content = ProtocolTextContent(text)
	}
	event.Protocol = &protocol
}

func removeModelProjectionContent(event *Event) {
	if event == nil || event.Message == nil || event.Protocol == nil {
		return
	}
	protocol := CloneEventProtocol(*event.Protocol)
	if protocol.Update == nil {
		event.Protocol = &protocol
		return
	}
	// Admitted agent mail requires an independent display text on replay,
	// even when the model message happens to contain the same text.
	mail := event.Type == EventTypeContext && IsCanonicalHistoryEvent(event) && IsAgentCommunicationProtocol(event)
	if !mail && protocolContentIsText(protocol.Update.Content, event.Message.TextContent()) {
		protocol.Update.Content = nil
	}
	if protocolUpdateCarriesMessageIdentity(protocol.Update) &&
		event.MessageID != "" &&
		protocol.Update.MessageID == event.MessageID {
		protocol.Update.MessageID = ""
	}
	switch EventTypeOf(event) {
	case EventTypeUser, EventTypeAssistant:
		if protocolUpdateHasOnlySessionUpdate(protocol.Update) && protocol.Permission == nil {
			protocol.Update = nil
		}
	}
	if protocol.Method == ProtocolMethodSessionUpdate && protocol.Update == nil && protocol.Permission == nil {
		event.Protocol = nil
		return
	}
	event.Protocol = &protocol
}

func protocolUpdateCarriesMessageIdentity(update *ProtocolUpdate) bool {
	if update == nil {
		return false
	}
	switch strings.TrimSpace(update.SessionUpdate) {
	case string(ProtocolUpdateTypeUserMessage),
		string(ProtocolUpdateTypeAgentMessage),
		string(ProtocolUpdateTypeAgentThought):
		return true
	default:
		return false
	}
}

func removeToolProjectionProtocol(event *Event) {
	if event == nil || event.Tool == nil || event.Protocol == nil {
		return
	}
	protocol := CloneEventProtocol(*event.Protocol)
	if protocol.Update != nil {
		switch strings.TrimSpace(protocol.Update.SessionUpdate) {
		case string(ProtocolUpdateTypeToolCall), string(ProtocolUpdateTypeToolUpdate):
			protocol.Update = nil
		}
	}
	if protocol.Method == ProtocolMethodSessionUpdate && protocol.Update == nil && protocol.Permission == nil {
		event.Protocol = nil
		return
	}
	event.Protocol = &protocol
}
