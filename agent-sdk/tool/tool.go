package tool

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/internal/jsonvalue"
)

// Tool is the minimal tool execution contract. Call reports failure through
// its error return. A failed call may include a diagnostic result.
type Tool interface {
	Definition() Definition
	Call(context.Context, Call) (Result, error)
}

// Call is one provider-neutral tool invocation.
type Call struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Metadata map[string]any  `json:"metadata,omitempty"`
}

// Result contains the ordered content produced by one tool invocation.
type Result struct {
	Content []ContentBlock `json:"content,omitempty"`
	// HostMetadata carries out-of-band receipt data for the host. It is
	// persisted with the result but not projected into model or script content.
	// Consumers must verify provenance before interpreting any field.
	HostMetadata map[string]json.RawMessage `json:"host_metadata,omitempty"`
}

// CloneCall returns one copy of one tool call.
func CloneCall(in Call) Call {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	out.Input = append(json.RawMessage(nil), in.Input...)
	out.Metadata = jsonvalue.CloneMap(in.Metadata)
	return out
}

// CloneResult returns one copy of one tool result.
func CloneResult(in Result, err error) (Result, error) {
	out := in
	out.Content = cloneContent(in.Content)
	out.HostMetadata = maps.Clone(in.HostMetadata)
	for key, value := range out.HostMetadata {
		out.HostMetadata[key] = append(json.RawMessage(nil), value...)
	}
	return out, err
}
