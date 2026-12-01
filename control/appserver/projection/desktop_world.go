package projection

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

const desktopWorldActionSummaryKey = "dev.caelis.dtw/action-summary"

func desktopWorldTitle(fact *session.EventTool) string {
	if fact.Binding == nil || fact.Binding.Name != fact.Name {
		return ""
	}
	for _, server := range []string{"dtw", "desktop-world"} {
		for _, method := range []string{"apps", "exec"} {
			if fact.Name != mcp.ServerToolNamePrefix(server)+method {
				continue
			}
			identity := mcp.BindingForDefinition(tool.Definition{Name: fact.Name, Metadata: map[string]any{
				mcp.MetadataKind: mcp.KindTool, mcp.MetadataPluginID: "desktop-world", mcp.MetadataServer: server,
				mcp.MetadataTool: method, mcp.MetadataSourceFingerprint: fact.Binding.Version,
			}})
			if identity != *fact.Binding {
				return ""
			}
			if method == "apps" {
				return fact.Name + " · Apps"
			}
			title := []string{fact.Name}
			if summary := desktopWorldActions(fact.Result); summary != "" {
				title = append(title, summary)
			}
			if app, ok := fact.Input["app"].(string); ok && app != "" {
				title = append(title, app)
			}
			return strings.Join(title, " · ")
		}
	}
	return ""
}

// The DTW MCP reply carries dispatch counts and selected acknowledgements
// from the execution ledger. Script source and arbitrary return values carry
// no evidence about which operations actually ran.
func desktopWorldActions(result *tool.Result) string {
	if result == nil {
		return ""
	}
	raw, hasHostSummary := result.HostMetadata[desktopWorldActionSummaryKey]
	if !hasHostSummary {
		// Older DTW receipts carried typed ledger data as structured output.
		var ok bool
		raw, ok = result.Structured()
		if !ok {
			return ""
		}
	}
	var data struct {
		ExecutionID string `json:"execution_id"`
		Effects     struct {
			Dispatch         map[string]int
			Interrupted      int
			Acknowledgements []struct {
				Operation string
				Confirmed string
				Error     string
			}
			Issues []struct {
				Code string
			}
			IssuesOmitted int `json:"issues_omitted"`
		}
	}
	if json.Unmarshal(raw, &data) != nil || data.ExecutionID == "" {
		return ""
	}
	var labels []string
	for _, acknowledgement := range data.Effects.Acknowledgements {
		// DTW copies the ledger operation (scene.<method>) into the acknowledgement.
		method, ok := strings.CutPrefix(acknowledgement.Operation, "scene.")
		if !ok {
			continue
		}
		switch method {
		case "click", "setValue", "move", "drag", "typeText", "keypress", "scroll", "focus", "quit":
			if !hasHostSummary {
				labels = append(labels, method)
			} else if code := desktopWorldEvidenceCode(acknowledgement.Confirmed); code != "" {
				labels = append(labels, method+" confirmed: "+code)
			} else if code := desktopWorldEvidenceCode(acknowledgement.Error); code != "" {
				labels = append(labels, code)
			}
		}
		if len(labels) == 3 {
			break
		}
	}
	for _, outcome := range []struct{ key, label string }{
		{"dispatched", "dispatched"}, {"unknown", "unknown"}, {"not_dispatched", "not dispatched"},
	} {
		if count := data.Effects.Dispatch[outcome.key]; count > 0 {
			labels = append(labels, fmt.Sprintf("%d %s", count, outcome.label))
		}
	}
	if count := data.Effects.Interrupted; count > 0 {
		labels = append(labels, fmt.Sprintf("%d interrupted", count))
	}
	for _, issue := range data.Effects.Issues[:min(3, len(data.Effects.Issues))] {
		if code := desktopWorldEvidenceCode(issue.Code); code != "" {
			labels = append(labels, code)
		}
	}
	if count := data.Effects.IssuesOmitted; count > 0 {
		labels = append(labels, fmt.Sprintf("%d more issues", count))
	}
	if hasHostSummary && len(labels) > 0 {
		// Distinguish verified host metadata from the historical structured
		// title grammar even when DTW emitted a JSON-only body.
		return "Action evidence: " + strings.Join(labels, ", ")
	}
	return strings.Join(labels, ", ")
}

// DTW ledger codes are machine identifiers, not log text. Keep arbitrary
// strings out of the bounded, comma-separated display title.
func desktopWorldEvidenceCode(code string) string {
	if code == "" || len(code) > 64 {
		return ""
	}
	for _, c := range code {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_':
		default:
			return ""
		}
	}
	return code
}
