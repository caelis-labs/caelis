package tuiapp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/surfaces/internal/transcript"
	"github.com/caelis-labs/caelis/surfaces/tui/acpprojector"
	"github.com/charmbracelet/x/ansi"
)

const desktopWorldDisplayKey = "tui.desktop_world"

// A Desktop World display is local to the TUI projection. Wire metadata can
// contain arbitrary strings or maps, but cannot populate this private type.
type desktopWorldDisplay struct {
	app           string
	search        bool
	query         string
	actions       []desktopWorldAction
	scopedEmpty   bool
	hasOutput     bool
	mixed         bool
	dispatchLabel string
}

func desktopWorldProjection(env eventstream.Envelope) bool {
	if env.Delivery == nil || env.Position == nil || env.Position.Durable == nil {
		return false
	}
	// External ACP tool updates are transient or mirrors. Native nested calls
	// are durable mirrors with the actual Code Mode parent in the Envelope.
	return env.Delivery.Mode == eventstream.DeliveryCanonical ||
		env.Delivery.Mode == eventstream.DeliveryMirror && env.ParentTool != nil &&
			env.ParentTool.ToolName == "js_exec" && env.ParentTool.ToolCallID != ""
}

func projectDesktopWorldDisplay(input transcript.ToolProjectionInput, event *transcript.Event) *desktopWorldDisplay {
	// The existing Control projector emits these titles only for the verified
	// Desktop World binding on native tool facts. Ordinary names, titles on
	// untrusted deliveries, and ACP display metadata carry no binding evidence.
	name := input.ToolName
	final := transcript.ToolStatusFinal(event.ToolStatus, event.ToolError)
	switch name {
	case "dtw__apps", "desktop_world__apps":
		if input.ToolTitle == name+" · Apps" {
			query, _ := input.RawInput["query"].(string)
			display := &desktopWorldDisplay{search: true, query: desktopWorldInline(query)}
			if final {
				display.recordAppsResult(input, event)
			}
			return display
		}
	case "dtw__exec", "desktop_world__exec":
		app, _ := input.RawInput["app"].(string)
		source, _ := input.RawInput["source"].(string)
		detail, ok := strings.CutPrefix(input.ToolTitle, name+" · ")
		if ok && app != "" && (detail == app || strings.HasSuffix(detail, " · "+app)) {
			display := &desktopWorldDisplay{app: desktopWorldAppLabel(app), actions: desktopWorldScriptActions(source)}
			if final {
				display.recordExecResult(input, event)
				if display.mixed && !event.ToolError {
					// Script syntax is intent. Settled mixed results name
					// write actions only when the ledger identifies them.
					display.actions = slices.DeleteFunc(display.actions, func(action desktopWorldAction) bool { return !action.read })
				}
			}
			if effects, ok := strings.CutSuffix(detail, " · "+app); ok {
				display.recordEffects(effects, event)
			}
			return display
		}
	}
	return nil
}

func desktopWorldAppLabel(app string) string {
	if i := strings.LastIndexAny(app, `/\`); i >= 0 && i < len(app)-1 {
		app = app[i+1:]
		for _, ext := range []string{".exe", ".app"} {
			if strings.HasSuffix(strings.ToLower(app), ext) && len(app) > len(ext) {
				app = app[:len(app)-len(ext)]
				break
			}
		}
	}
	return desktopWorldInline(app)
}

func desktopWorldInline(text string) string {
	return strings.Join(strings.Fields(sanitizeRenderableText(text)), " ")
}

// Control emits acknowledged DTW operations before the dispatch outcome
// counts in this title. Counts alone cannot identify an operation.
func (d *desktopWorldDisplay) recordEffects(effects string, event *transcript.Event) {
	effects, verified := strings.CutPrefix(effects, "Action evidence: ")
	var acknowledged []desktopWorldAction
	var evidence, dispatch []string
	uncertain := false
	for _, part := range strings.Split(effects, ", ") {
		method, proof, confirmed := strings.Cut(part, " confirmed: ")
		if action, ok := desktopWorldActions[method]; ok && !action.read && len(acknowledged) < 2 {
			acknowledged = append(acknowledged, action)
			if confirmed {
				evidence = append(evidence, "Confirmed native readback: "+proof)
			}
		}
		for _, outcome := range []string{" dispatched", " unknown", " not dispatched", " interrupted"} {
			label, found := strings.CutSuffix(part, outcome)
			if !found {
				continue
			}
			if count, err := strconv.Atoi(label); err == nil && count > 0 {
				uncertain = uncertain || outcome != " dispatched"
				dispatch = append(dispatch, part)
			}
		}
	}
	if verified && len(dispatch) > 0 {
		evidence = append(evidence, "Dispatch: "+strings.Join(dispatch, ", "))
		if !event.ToolError && len(acknowledged) == 0 {
			d.actions = nil
			d.dispatchLabel = "Mixed input outcomes"
			if len(dispatch) == 1 {
				switch part := dispatch[0]; {
				case strings.HasSuffix(part, " not dispatched"):
					d.dispatchLabel = "Input not dispatched"
				case strings.HasSuffix(part, " dispatched"):
					d.dispatchLabel = "Input dispatched"
				default:
					d.dispatchLabel = "Input outcome uncertain"
				}
			}
		}
	}
	if len(evidence) > 0 {
		if !event.ToolOutputSynthetic {
			evidence = append([]string{event.ToolOutput}, evidence...)
		}
		event.ToolOutput = strings.TrimSpace(strings.Join(evidence, "\n"))
		event.ToolOutputSynthetic = false
		d.hasOutput = true
	}
	if !event.ToolError && (uncertain || len(acknowledged) > 0 && (verified || len(d.actions) == 0 || d.observation())) {
		d.actions = acknowledged
	}
}

func (d *desktopWorldDisplay) recordAppsResult(input transcript.ToolProjectionInput, event *transcript.Event) {
	output := transcript.RawMap(input.RawOutput)
	apps, ok := output["apps"].([]any)
	d.scopedEmpty = ok && len(apps) == 0 && output["next"] == nil && output["error"] == nil
	if body, found := mixedDesktopWorldBody(input); found {
		if rows, listed := body.sections[desktopWorldAppsSection]; listed {
			next, hasNext := body.header["next"]
			d.scopedEmpty = slices.Equal(rows, []string{"(none)"}) && hasNext && next == nil && body.header["error"] == nil
			event.ToolError = event.ToolError || body.header["error"] != nil
			event.ToolOutput = body.text
			event.ToolOutputSynthetic = false
			return
		}
	}
	event.ToolError = event.ToolError || output["error"] != nil
	// Preserve the original output for disclosure, including replies whose
	// ACP content only carries a generic status.
	text := strings.TrimSpace(event.ToolOutput)
	if len(output) > 0 && (event.ToolOutputSynthetic || text == "" || text == "completed" || text == "failed") {
		if raw, err := json.MarshalIndent(output, "", "  "); err == nil {
			event.ToolOutput = string(raw)
			event.ToolOutputSynthetic = false
		}
	}
}

// Nested native calls may carry only bounded ACP content. Read the DTW
// response from its own result, never from the enclosing script's return.
func (d *desktopWorldDisplay) recordExecResult(input transcript.ToolProjectionInput, event *transcript.Event) {
	if body, ok := mixedDesktopWorldBody(input); ok {
		d.recordMixedExecResult(body, event)
		return
	}
	output := transcript.RawMap(input.RawOutput)
	if len(output) == 0 {
		for _, content := range acpToolContentToDisplay(input.Content) {
			text := acpprojector.FormatToolContent([]acpprojector.ToolContent{content})
			if json.Unmarshal([]byte(text), &output) == nil && len(output) != 0 {
				break
			}
			output = nil
		}
	}
	var plain string
	if len(output) == 0 && !event.ToolOutputSynthetic {
		plain = desktopWorldReadableText(event.ToolOutput)
	}

	failure, _ := output["failure"].(map[string]any)
	event.ToolError = event.ToolError || output["error"] != nil || len(failure) != 0
	if event.ToolError {
		message := firstNonEmpty(toolFailureMessage(output["error"]), toolFailureMessage(failure), plain)
		event.ToolOutput = strings.Join(d.execFailureDetails(failure, message), "\n")
	} else {
		value, _ := output["value"].(map[string]any)
		text := firstNonEmpty(desktopWorldResultValue(output["result"]), desktopWorldResultValue(value["result"]),
			desktopWorldResultValue(output["text"]), plain)
		printed := firstNonEmpty(desktopWorldResultValue(output["output"]), desktopWorldResultValue(value["console"]))
		if printed != "" && printed != text {
			text = strings.TrimSpace(text + "\n" + printed)
		}
		event.ToolOutput = text
	}
	event.ToolOutputSynthetic = event.ToolOutput == ""
}

func (d *desktopWorldDisplay) execFailureDetails(failure map[string]any, message string) []string {
	var details []string
	if message != "" {
		details = append(details, message)
	}
	// Earlier acknowledgements describe earlier actions. The failure names
	// the operation whose summary should be highlighted.
	operation, _ := failure["operation"].(string)
	if method, ok := strings.CutPrefix(operation, "scene."); ok {
		if action, known := desktopWorldActions[method]; known {
			d.actions = []desktopWorldAction{action}
		}
	}
	if operation == "" {
		operation, _ = failure["kind"].(string)
	}
	code, _ := failure["code"].(string)
	if step, ok := failure["call"].(float64); ok && step > 0 && operation != "" {
		details = append(details, fmt.Sprintf("Step %g (%s): %s", step, operation, firstNonEmpty(code, "failed")))
	}
	return details
}

func desktopWorldResultValue(value any) string {
	switch v := value.(type) {
	case string:
		return desktopWorldReadableText(v)
	case bool, float64, json.Number:
		return fmt.Sprint(v)
	case map[string]any:
		for _, key := range []string{"text", "message", "value"} {
			if text, ok := v[key].(string); ok {
				if result := desktopWorldReadableText(text); result != "" {
					return result
				}
			}
		}
	case []any:
		var lines []string
		for _, item := range v {
			if line := desktopWorldResultValue(item); line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

func desktopWorldReadableText(text string) string {
	text = strings.TrimSpace(sanitizeRenderableText(text))
	switch strings.ToLower(text) {
	case "completed", "failed", "interrupted", "terminated", "canceled", "cancelled", "(no output)":
		return ""
	}
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") && json.Valid([]byte(text)) {
		return ""
	}
	return text
}

func structuredToolFailureMessage(text string) string {
	var raw map[string]any
	if json.Unmarshal([]byte(text), &raw) == nil {
		return toolFailureMessage(raw["error"])
	}
	return ""
}

func toolFailureMessage(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case map[string]any:
		text, _ := value["message"].(string)
		code, _ := value["code"].(string)
		return firstNonEmpty(text, code)
	}
	return ""
}

func (d *desktopWorldDisplay) visible(failed bool) bool {
	return failed || d.search || d.hasOutput || len(d.actions) > 0
}

func (d *desktopWorldDisplay) observation() bool {
	return d.search || len(d.actions) > 0 && d.actions[0].read
}

func (d *desktopWorldDisplay) sameObservation(other *desktopWorldDisplay) bool {
	return d.observation() && d.app == other.app && d.search == other.search && d.query == other.query &&
		d.scopedEmpty == other.scopedEmpty && slices.Equal(d.actions, other.actions)
}

func (d *desktopWorldDisplay) label(width int, failed bool) string {
	if d.search {
		category := "Find apps"
		if d.scopedEmpty && !failed {
			category = "No apps in scope"
		}
		if d.query != "" {
			prefix := category + " for “"
			if room := width - displayColumns(prefix) - 1; room > 1 {
				return prefix + ansi.Truncate(d.query, room, "…") + "”"
			}
		}
		return ansi.Truncate(category, width, "…")
	}
	if len(d.actions) == 0 {
		if failed {
			return desktopWorldTargetLabel("Desktop action", "Action", d.app, width)
		}
		if d.dispatchLabel != "" {
			return desktopWorldTargetLabel(d.dispatchLabel, "Input", d.app, width)
		}
		if d.hasOutput {
			return desktopWorldTargetLabel("Desktop script", "Script", d.app, width)
		}
		return ""
	}
	long := desktopWorldSentence(desktopWorldActionList(d.actions, " and ", false))
	short := desktopWorldSentence(desktopWorldActionList(d.actions, ", ", true))
	return desktopWorldTargetLabel(long, short, d.app, width)
}

func desktopWorldTargetLabel(long, short, app string, width int) string {
	if app == "" {
		return ansi.Truncate(long, width, "…")
	}
	const in = " in "
	if title := long + in + app; displayColumns(title) <= width {
		return title
	}
	available := width - displayColumns(in)
	minTarget := minInt(displayColumns(app), 3)
	if available < minTarget+4 {
		return ansi.Truncate(short, width, "…")
	}
	actionWidth := available - minTarget
	detail := strings.NewReplacer("“", "", "”", "", " and ", ", ").Replace(long)
	switch {
	case displayColumns(detail+in+app) <= width:
		return detail + in + app
	case displayColumns(long) <= actionWidth:
		short = long
	case displayColumns(detail) <= actionWidth:
		short = detail
	case displayColumns(short) > actionWidth:
		short = strings.ReplaceAll(short, ", ", "/")
	}
	action := ansi.Truncate(short, actionWidth, "…")
	return action + in + ansi.Truncate(app, available-displayColumns(action), "…")
}

func desktopWorldActionList(actions []desktopWorldAction, separator string, compact bool) string {
	parts := make([]string, 0, len(actions))
	for _, action := range actions {
		phrase := action.phrase
		if compact {
			phrase = action.short
		}
		parts = append(parts, phrase)
	}
	return strings.Join(parts, separator)
}

func desktopWorldSentence(line string) string {
	return strings.ToUpper(line[:1]) + line[1:]
}
