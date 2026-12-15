package mcp

import (
	"encoding/json"

	"github.com/caelis-labs/caelis/agent-sdk/internal/jsonvalue"
	"github.com/caelis-labs/caelis/agent-sdk/internal/toolsearch"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

const MaxToolSearchResultPromptTokens = 8192

// ToolSearchResult is the canonical result emitted by tool_search.
type ToolSearchResult = toolsearch.Result

// ToolSearchDiscoveredTool identifies a deferred tool and its accepted schema.
type ToolSearchDiscoveredTool = toolsearch.DiscoveredTool

// ToolSearchFunctionContract describes nested function discovery results.
type ToolSearchFunctionContract = toolsearch.FunctionContract

// NewToolSearchResult constructs one canonical tool_search result from deferred
// tool definitions.
func NewToolSearchResult(definitions []tool.Definition) ToolSearchResult {
	result := ToolSearchResult{
		Tools: make([]ToolSearchDiscoveredTool, 0, len(definitions)),
	}
	for _, def := range definitions {
		result.Tools = append(result.Tools, NewToolSearchDiscoveredTool(def))
	}
	result.Count = len(result.Tools)
	return result
}

// NewToolSearchDiscoveredTool converts one deferred definition into the
// tool_search result contract.
func NewToolSearchDiscoveredTool(def tool.Definition) ToolSearchDiscoveredTool {
	entry := ToolSearchDiscoveredTool{
		Name:         def.Name,
		Description:  def.Description,
		InputSchema:  jsonvalue.CloneMap(def.InputSchema),
		OutputSchema: jsonvalue.CloneMap(def.OutputSchema),
	}
	if binding := BindingForDefinition(def); binding.Identity != "" {
		entry.Binding = &binding
	}
	return entry
}

// ParseToolSearchOutput decodes a tool_search result. Invalid payloads return an empty result.
func ParseToolSearchOutput(output map[string]any) ToolSearchResult { return toolsearch.Parse(output) }

// EstimateToolSearchResultPromptTokens returns the approximate model-context
// cost of the complete serialized ToolSearch result, including projected source
// metadata. It deliberately uses serialized bytes so the admission budget is
// no weaker than the shared tool-result truncation budget for non-ASCII text.
func EstimateToolSearchResultPromptTokens(result ToolSearchResult) int {
	const bytesPerSearchToken = 4
	raw, err := json.Marshal(result)
	if err != nil {
		return MaxToolSearchResultPromptTokens + 1
	}
	if len(raw) == 0 {
		return 0
	}
	tokens := len(raw) / bytesPerSearchToken
	if len(raw)%bytesPerSearchToken != 0 {
		tokens++
	}
	return tokens
}
