package tuiapp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/surfaces/internal/transcript"
	"github.com/caelis-labs/caelis/surfaces/tui/acpprojector"
)

const desktopWorldAppsSection = "Apps (app, name, state)"

type desktopWorldMixedBody struct {
	header   map[string]any
	sections map[string][]string
	text     string
}

// Parse only the verified tool's first text block. DTW escapes line breaks in
// labels and values, so a heading on its own line cannot come from a value.
func mixedDesktopWorldBody(input transcript.ToolProjectionInput) (desktopWorldMixedBody, bool) {
	for _, content := range acpToolContentToDisplay(input.Content) {
		text := acpprojector.FormatToolContent([]acpprojector.ToolContent{content})
		header, sections, ok := strings.Cut(text, "\n\n")
		if !ok {
			continue
		}
		body := desktopWorldMixedBody{text: text, sections: map[string][]string{}}
		if json.Unmarshal([]byte(header), &body.header) != nil || body.header == nil {
			continue
		}
		for section := range strings.SplitSeq(sections, "\n\n") {
			name, rows, found := strings.Cut(section, "\n")
			if !found || name == "" || !strings.HasPrefix(rows, "  ") {
				continue
			}
			for row := range strings.SplitSeq(rows, "\n") {
				if value, indented := strings.CutPrefix(row, "  "); indented {
					body.sections[name] = append(body.sections[name], value)
				}
			}
		}
		if len(body.sections) != 0 {
			return body, true
		}
	}
	return desktopWorldMixedBody{}, false
}

func (d *desktopWorldDisplay) recordMixedExecResult(body desktopWorldMixedBody, event *transcript.Event) {
	d.mixed = true
	header := body.header
	failure, _ := header["failure"].(map[string]any)
	event.ToolError = event.ToolError || header["error"] != nil || len(failure) > 0
	var details []string
	if event.ToolError {
		if message := firstNonEmpty(toolFailureMessage(header["error"]), toolFailureMessage(failure)); message != "" {
			details = append(details, message)
		}
		operation, _ := failure["operation"].(string)
		if method, ok := strings.CutPrefix(operation, "scene."); ok {
			if action, known := desktopWorldActions[method]; known {
				d.actions = []desktopWorldAction{action}
			}
		}
		if len(failure) != 0 {
			if operation == "" {
				operation, _ = failure["kind"].(string)
			}
			code, _ := failure["code"].(string)
			if step, ok := failure["call"].(float64); ok && step > 0 && operation != "" {
				details = append(details, fmt.Sprintf("Step %g (%s): %s", step, operation,
					firstNonEmpty(code, "failed")))
			}
		}
	} else if value := desktopWorldResultValue(header["result"]); value != "" {
		details = append(details, value)
	}
	if printed := body.sections["Script output"]; len(printed) != 0 {
		for _, line := range printed {
			var value string
			if json.Unmarshal([]byte(line), &value) == nil {
				details = append(details, sanitizeRenderableText(value))
			}
		}
	} else if value := desktopWorldResultValue(header["output"]); value != "" {
		details = append(details, value)
	}

	if rows := body.sections["Action issues"]; len(rows) > 0 {
		details = append(details, "Action issues:\n  "+strings.Join(rows, "\n  "))
	}
	event.ToolOutput = strings.TrimSpace(strings.Join(details, "\n"))
	event.ToolOutputSynthetic = event.ToolOutput == ""
	d.hasOutput = !event.ToolOutputSynthetic
}
