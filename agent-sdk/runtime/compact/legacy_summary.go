package compact

import (
	"encoding/json"
	"strings"
)

// SummaryText omits the retired Runtime-only appendix from model context.
// Stored checkpoints and transcript previews keep their original text. Remove
// this reader when supported Session history no longer contains version 1 blocks.
func SummaryText(text string) string {
	const open = "<caelis_background version=\"1\">\n"
	const close = "\n</caelis_background>"
	text = strings.TrimSpace(text)
	if !strings.HasSuffix(text, close) {
		return text
	}
	index := strings.LastIndex(text, open)
	if index < 0 || index > 0 && text[index-1] != '\n' {
		return text
	}
	var legacy map[string]json.RawMessage
	body := text[index+len(open) : len(text)-len(close)]
	if json.Unmarshal([]byte(body), &legacy) != nil || len(legacy) == 0 {
		return text
	}
	for name := range legacy {
		if name != "plan" && name != "active_subagent_handle" {
			return text
		}
	}
	return strings.TrimSpace(text[:index])
}
