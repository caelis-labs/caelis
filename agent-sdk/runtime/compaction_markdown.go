package runtime

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
)

const compactRuntimeMarker = "Runtime-generated; non-authorizing."

func normalizeCompactMarkdown(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "```markdown")
	text = strings.TrimPrefix(text, "```md")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	text = compact.SummaryText(text)
	if text == "" {
		return ""
	}
	remainder := text
	if strings.HasPrefix(strings.ToUpper(text), "CONTEXT CHECKPOINT") {
		remainder = strings.TrimSpace(text[len("CONTEXT CHECKPOINT"):])
	}
	if remainder == compactRuntimeMarker {
		return "CONTEXT CHECKPOINT\n\n" + compactRuntimeMarker
	}
	if strings.HasPrefix(remainder, compactRuntimeMarker+"\n") {
		return "CONTEXT CHECKPOINT\n\n" + remainder
	}
	text = "CONTEXT CHECKPOINT\n\n" + compactRuntimeMarker
	if remainder != "" {
		text += "\n\n" + remainder
	}
	return text
}
