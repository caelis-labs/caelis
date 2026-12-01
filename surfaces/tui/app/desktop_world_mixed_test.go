package tuiapp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestDesktopWorldOutputRendersLiveAndReplay(t *testing.T) {
	const (
		apps          = "{\"coverage\":{\"status\":\"partial\"},\"next\":null}\n\nApps (app, name, state)\n  (none)"
		script        = "{\"execution_id\":\"read\"}\n\nScript output\n  \"Printed note\""
		failureHeader = `{"error":{"message":"No matching control"},"execution_id":"failed","failure":{"call":1,"code":"selector_not_found","operation":"scene.click"}}`
		failed        = failureHeader + "\n\nScript output\n  \"Before click\"\n\nAction issues\n  call=1 code=\"selector_not_found\" dispatch=\"not_dispatched\" operation=\"scene.click\""
	)
	receipt := func(fact *session.EventTool, status string, body tool.ContentBlock, evidence string) *session.Event {
		result := *fact
		result.Status = status
		result.Result = &tool.Result{Content: []tool.ContentBlock{body}}
		if evidence != "" {
			result.Result.HostMetadata = map[string]json.RawMessage{"dev.caelis.dtw/action-summary": json.RawMessage(evidence)}
		}
		message := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{
			ToolUseID: result.ID, Name: result.Name, Content: tool.ModelParts(result.Result.Content), IsError: status == "failed",
		}})
		return &session.Event{Type: session.EventTypeToolResult, Tool: &result, Message: &message}
	}
	a := desktopTraceFact("apps", "dtw", "apps", "desktop-world", map[string]any{"query": "Fixture"})
	e := desktopTraceFact("exec", "dtw", "exec", "desktop-world", map[string]any{"app": "Notes", "source": `print("Printed note");`})
	f := desktopTraceFact("failure", "dtw", "exec", "desktop-world", map[string]any{"app": "Notes", "source": `print("Before click");await app.click("Save");`})
	for _, tc := range []struct {
		name string
		body tool.ContentBlock
		want []string
	}{
		{"mixed", tool.Text(failed), []string{"Before click", "Action issues:", "call=1 code=\"selector_not_found\""}},
		{"explicit-json", tool.StructuredContent{Value: json.RawMessage(failureHeader)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []*session.Event{
				desktopTraceToolStart(a), receipt(a, "completed", tool.Text(apps), ""),
				desktopTraceToolStart(e), receipt(e, "completed", tool.Text(script), ""),
				desktopTraceToolStart(f), receipt(f, "failed", tc.body, `{"execution_id":"failed","effects":{"dispatch":{"not_dispatched":1},"issues":[{"code":"selector_not_found"}]}}`),
			}
			for _, replay := range []bool{false, true} {
				m, b := desktopTraceModel(t, events, 112, replay)
				ctx := m.blockRenderContext(112)
				clickScriptToken(t, m, b, ctx, acpStableExplorationClickToken("computer:"+a.ID))
				collapsed := joinRenderedPlain(b.Render(ctx))
				if !strings.Contains(collapsed, "No apps in scope") || !strings.Contains(collapsed, "Desktop script in Notes") {
					t.Fatalf("replay=%v lost mixed result labels:\n%s", replay, collapsed)
				}
				for _, id := range []string{a.ID, e.ID, f.ID} {
					clickScriptToken(t, m, b, ctx, acpToolPanelClickToken(id))
				}
				rendered := joinRenderedPlain(b.Render(ctx))
				for _, want := range append([]string{"Apps (app, name, state)", "Printed note", "No matching control", "Step 1 (scene.click): selector_not_found", "Dispatch: 1 not dispatched"}, tc.want...) {
					if !strings.Contains(rendered, want) {
						t.Errorf("replay=%v missing %q:\n%s", replay, want, rendered)
					}
				}
			}
		})
	}
}

func TestDesktopWorldDispatchDoesNotClaimReadback(t *testing.T) {
	for _, tc := range []struct{ name, source, meta, label, detail, absent string }{
		{"dispatch", `await app.click({selector:{role:"button",text:"Save"}});`,
			`{"execution_id":"exe_save","effects":{"dispatch":{"dispatched":1}}}`,
			"Input dispatched in Notes", "Dispatch: 1 dispatched", "Confirmed native readback"},
		{"readback", `await app.setValue({target:"w1.e1",value:"note"});`,
			`{"execution_id":"exe_value","effects":{"dispatch":{"dispatched":1},"acknowledgements":[{"call":1,"operation":"scene.setValue","confirmed":"element_value_set"}]}}`,
			"Set a value in Notes", "Confirmed native readback: element_value_set", "Input dispatched in Notes"},
	} {
		for _, presentation := range []string{"mixed", "json-only"} {
			t.Run(tc.name+"/"+presentation, func(t *testing.T) {
				fact := desktopTraceFact("exec", "dtw", "exec", "desktop-world", map[string]any{"app": "Notes", "source": tc.source})
				settled := *fact
				settled.Status = "completed"
				const header = `{"status":"completed"}`
				var body tool.ContentBlock = tool.StructuredContent{Value: json.RawMessage(header)}
				if presentation == "mixed" {
					body = tool.Text(header + "\n\nElements (id role \"name\")\n  w1.e1 button \"Save\" [press]")
				}
				settled.Result = &tool.Result{
					Content:      []tool.ContentBlock{body},
					HostMetadata: map[string]json.RawMessage{"dev.caelis.dtw/action-summary": json.RawMessage(tc.meta)},
				}
				msg := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{
					ToolUseID: fact.ID, Name: fact.Name, Content: tool.ModelParts(settled.Result.Content),
				}})
				for _, replay := range []bool{false, true} {
					m, b := desktopTraceModel(t, []*session.Event{desktopTraceToolStart(fact), {Type: session.EventTypeToolResult, Tool: &settled, Message: &msg}}, 112, replay)
					ctx := m.blockRenderContext(112)
					clickScriptToken(t, m, b, ctx, acpToolPanelClickToken(fact.ID))
					got := joinRenderedPlain(b.Render(ctx))
					if !strings.Contains(got, tc.label) || !strings.Contains(got, tc.detail) || strings.Contains(got, tc.absent) {
						t.Fatalf("replay=%v wrong action evidence:\n%s", replay, got)
					}
				}
			})
		}
	}
}
