package acpmeta

import (
	"encoding/json"
	"strings"
)

// RemoveV2PrivateMeta removes the product's reserved metadata from a v2 wire
// entity while preserving a peer's opaque extension fields and exact values.
func RemoveV2PrivateMeta(fields map[string]json.RawMessage) bool {
	var meta map[string]json.RawMessage
	if json.Unmarshal(fields["_meta"], &meta) != nil {
		return false
	}
	changed := false
	for key := range meta {
		if v2PrivateKey(key) {
			delete(meta, key)
			changed = true
		}
	}
	if changed {
		if len(meta) == 0 {
			delete(fields, "_meta")
		} else {
			fields["_meta"], _ = json.Marshal(meta)
		}
	}
	return changed
}

func v2PrivateKey(key string) bool {
	switch key {
	case "caelis", TerminalInfoKey, TerminalOutputKey, TerminalOutputDeltaKey, TerminalExitKey:
		return true
	default:
		return strings.HasPrefix(key, "caelis/") || strings.HasPrefix(key, "caelis.")
	}
}
