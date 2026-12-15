package toolpolicy

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func matchesMCPSourceConsent(rules []sessionprofile.MCPSourceConsent, remote, fingerprint string, input json.RawMessage) bool {
	for _, rule := range rules {
		if rule.Tool != remote || rule.SourceFingerprint != fingerprint {
			continue
		}
		switch rule.Scope {
		case "tool":
			return true
		case "operations":
			operation := mcpOperation(input, rule.OperationPath)
			return operation != "" && slices.Contains(rule.Operations, operation)
		}
	}
	return false
}

// Inspect each object before decoding to a map could discard duplicate keys.
// A case alias, flattened path or competing top-level discriminator can have
// different meanings to a server's decoder. Leave those calls to normal policy.
func mcpOperation(input json.RawMessage, path string) string {
	if !json.Valid(input) {
		return ""
	}
	fields := strings.Split(path, ".")
	for i, field := range fields {
		decoder := json.NewDecoder(bytes.NewReader(input))
		if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
			return ""
		}
		var selected json.RawMessage
		remaining := strings.Join(fields[i:], ".")
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return ""
			}
			var value json.RawMessage
			if decoder.Decode(&value) != nil {
				return ""
			}
			name := key.(string)
			if name == field && selected == nil {
				selected = value
			} else if strings.EqualFold(name, field) || strings.EqualFold(name, fields[len(fields)-1]) || strings.EqualFold(name, remaining) {
				return ""
			}
		}
		input = selected
	}
	var operation string
	if json.Unmarshal(input, &operation) != nil {
		return ""
	}
	return operation
}
