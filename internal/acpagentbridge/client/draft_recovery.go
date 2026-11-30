package client

import (
	"bytes"
	"encoding/json"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
)

// Recovery and validation belong to the SDK. Only copy fields owned by the
// recognized variant; unrelated extensions keep their original payload.
func recoverDraftUpdateFields(update v2.SessionUpdate, fields map[string]json.RawMessage) (bool, error) {
	var keys []string
	switch {
	case update.ToolCallUpdate != nil:
		keys = []string{"_meta", "content", "kind", "locations", "name", "status", "title"}
	case update.UserMessage != nil, update.AgentMessage != nil, update.AgentThought != nil:
		keys = []string{"_meta", "content"}
	case update.UserMessageChunk != nil, update.AgentMessageChunk != nil, update.AgentThoughtChunk != nil:
		keys = []string{"_meta", "content"}
	case update.TerminalUpdate != nil:
		keys = []string{"_meta", "command", "cwd", "exitStatus", "output", "size"}
	case update.ConfigOptionUpdate != nil:
		keys = []string{"_meta", "configOptions"}
	case update.AvailableCommandsUpdate != nil:
		keys = []string{"_meta", "availableCommands"}
	case update.PlanUpdate != nil:
		keys = []string{"_meta", "plan"}
	default:
		return false, nil
	}
	// Avoid materializing the SDK value for identity-only observations and
	// already empty content lists. These frequent frames cannot carry recovery.
	supplied := false
	for _, key := range keys {
		if raw, present := fields[key]; present {
			if key != "content" || !bytes.Equal(bytes.TrimSpace(raw), []byte("[]")) {
				supplied = true
				break
			}
		}
	}
	if !supplied {
		return false, nil
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return false, err
	}
	var recovered map[string]json.RawMessage
	if err := json.Unmarshal(raw, &recovered); err != nil {
		return false, err
	}
	changed := false
	for _, key := range keys {
		if _, supplied := fields[key]; !supplied {
			continue
		}
		if value, present := recovered[key]; present {
			if !bytes.Equal(fields[key], value) {
				fields[key] = value
				changed = true
			}
		} else {
			delete(fields, key)
			changed = true
		}
	}
	return changed, nil
}
