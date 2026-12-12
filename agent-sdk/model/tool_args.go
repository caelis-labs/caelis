package model

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// ParseToolCallArgs parses tool-call argument JSON with compatibility fallback.
// It accepts common model outputs such as fenced JSON and quoted JSON strings.
func ParseToolCallArgs(raw string) (map[string]any, error) {
	var out map[string]any
	if err := json.Unmarshal([]byte(toolCallArgObject(raw)), &out); err != nil {
		return nil, err
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// ParseToolCallArgsRaw parses tool-call argument JSON and returns valid object
// JSON without decoding numbers through float64. It accepts the same
// compatibility wrappers as ParseToolCallArgs. The returned bytes use the same
// whitespace and HTML escaping as durable JSON encoding, so a live tool-call
// prefix is identical to its replayed form.
func ParseToolCallArgsRaw(raw string) (json.RawMessage, error) {
	trimmed := toolCallArgObject(raw)
	// Marshaling a RawMessage validates the entire object and applies the
	// durable encoder's escaping without constructing a tree of Go values.
	if strings.HasPrefix(trimmed, "{") {
		if canonical, err := json.Marshal(json.RawMessage(trimmed)); err == nil {
			return canonical, nil
		}
	}
	// Keep the existing diagnostics for invalid, trailing or non-object JSON.
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("invalid tool arguments: multiple JSON values")
		}
		return nil, err
	}
	if decoded == nil {
		return json.RawMessage(`{}`), nil
	}
	if _, ok := decoded.(map[string]any); !ok {
		return nil, fmt.Errorf("json: cannot unmarshal %T into Go value of type map[string]interface {}", decoded)
	}
	return json.Marshal(json.RawMessage(trimmed))
}

// The provider may quote an object or a fenced block once. Neither a string
// nor a fence can itself be a JSON object, so both parsers can unwrap first.
// Empty wrappers remain invalid, unlike absent input.
func toolCallArgObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if trimmed[0] == '"' {
		var inner string
		if json.Unmarshal([]byte(trimmed), &inner) == nil && strings.TrimSpace(inner) != "" {
			trimmed = strings.TrimSpace(inner)
		}
	}
	if body := stripCodeFence(trimmed); body != "" {
		return body
	}
	return trimmed
}

func stripCodeFence(input string) string {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 2 {
		return trimmed
	}
	end := -1
	for i := len(lines) - 1; i >= 1; i-- {
		if strings.TrimSpace(lines[i]) == "```" {
			end = i
			break
		}
	}
	if end <= 0 {
		return trimmed
	}
	body := strings.Join(lines[1:end], "\n")
	return strings.TrimSpace(body)
}
