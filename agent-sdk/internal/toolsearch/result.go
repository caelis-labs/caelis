// Package toolsearch defines the durable tool search result shared by the
// adapter and Session projections. Decoding it never opens an MCP transport.
package toolsearch

import (
	"encoding/json"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// Name is the canonical search tool name.
const Name = "tool_search"

// Result is the canonical JSON result contract emitted by tool_search.
type Result struct {
	Tools        []DiscoveredTool `json:"tools,omitempty"`
	Count        int              `json:"count,omitempty"`
	Truncated    bool             `json:"truncated,omitempty"`
	OmittedCount int              `json:"omitted_count,omitempty"`
	// Next is the last emitted name when an exact service has another page.
	Next string `json:"next,omitempty"`
}

// DiscoveredTool identifies one deferred tool. The full accepted schema is returned in discovery results.
type DiscoveredTool struct {
	Description  string            `json:"description,omitempty"`
	InputSchema  map[string]any    `json:"input_schema,omitempty"`
	OutputSchema map[string]any    `json:"output_schema,omitempty"`
	Name         string            `json:"name,omitempty"`
	Binding      *tool.Binding     `json:"binding,omitempty"`
	Function     *FunctionContract `json:"function,omitempty"`
}

// FunctionContract accepts the nested function shape used by some
// provider tool payloads when parsing old or hand-written search results.
type FunctionContract struct {
	Name string `json:"name,omitempty"`
}

// Parse decodes one tool_search output map into the canonical
// result type. Invalid payloads return an empty result.
func Parse(output map[string]any) Result {
	if len(output) == 0 {
		return Result{}
	}
	raw, err := json.Marshal(output)
	if err != nil {
		return Result{}
	}
	var result Result
	if err := json.Unmarshal(raw, &result); err != nil {
		return Result{}
	}
	if result.Count == 0 && len(result.Tools) > 0 {
		result.Count = len(result.Tools)
	}
	return result
}

// DiscoveredToolNames returns exact names in the result; it grants no call eligibility.
func (r Result) DiscoveredToolNames() []string {
	if len(r.Tools) == 0 {
		return nil
	}
	names := make([]string, 0, len(r.Tools))
	for _, discovered := range r.Tools {
		if name := strings.TrimSpace(discovered.Name); name != "" {
			names = append(names, name)
			continue
		}
		if discovered.Function != nil {
			if name := strings.TrimSpace(discovered.Function.Name); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}
