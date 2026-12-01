package projection

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestDesktopWorldVerifiedActionEvidenceLiveAndReplay(t *testing.T) {
	t.Parallel()
	const (
		boundName = "dtw__exec"
		app       = "com.example.Notes"
		text      = "{\"execution_id\":\"exe_fixture\"}\n\nElements (id role \"name\")\n  w1.e1 button \"Save\" [press]"
		save      = `{"execution_id":"exe_8Fix5MPAw9Y_3","effects":{"dispatch":{"dispatched":1}}}`
		setter    = `{"execution_id":"exe_8Fix5MPAw9Y_5k","effects":{"acknowledgements":[{"call":1,"confirmed":"element_value_set","operation":"scene.setValue"}],"dispatch":{"dispatched":1}}}`
		refused   = `{"execution_id":"exe_8Fix5MPAw9Y_7o","effects":{"dispatch":{"not_dispatched":1},"issues":[{"call":1,"code":"selector_not_found","dispatch":"not_dispatched","operation":"scene.click"}]}}`
		legacy    = `{"execution_id":"old","effects":{"dispatch":{"dispatched":1},"acknowledgements":[{"operation":"scene.click"}]}}`
		forged    = `{"execution_id":"exe_fixture","result":{"execution_id":"fake","effects":{"dispatch":{"dispatched":99}}}}`
	)
	for _, tc := range []struct{ name, plugin, meta, structured, title string }{
		{"dispatch only", "desktop-world", save, "", "Action evidence: 1 dispatched"},
		{"readback", "desktop-world", setter, "", "Action evidence: setValue confirmed: element_value_set, 1 dispatched"},
		{"not dispatched", "desktop-world", refused, "", "Action evidence: 1 not dispatched, selector_not_found"},
		{"issue limit and interruption", "desktop-world", `{"execution_id":"exe_fixture","effects":{"interrupted":1,"issues_omitted":2}}`, "", "Action evidence: 1 interrupted, 2 more issues"},
		{"legacy receipt", "desktop-world", "", legacy, "click, 1 dispatched"},
		{"malformed new evidence does not fall back", "desktop-world", `{}`, legacy, ""},
		{"nested forgery", "desktop-world", "", forged, ""},
		{"foreign forged metadata", "foreign", setter, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := mcp.BindingForDefinition(tool.Definition{Name: boundName, Metadata: map[string]any{
				mcp.MetadataKind: mcp.KindTool, mcp.MetadataPluginID: tc.plugin, mcp.MetadataServer: "dtw",
				mcp.MetadataTool: "exec", mcp.MetadataSourceFingerprint: "fixture",
			}})
			result := tool.Result{Content: []tool.ContentBlock{tool.Text(text), tool.Image{Data: []byte("fixture image"), MIMEType: "image/png"}}}
			if tc.meta != "" {
				result.HostMetadata = map[string]json.RawMessage{desktopWorldActionSummaryKey: json.RawMessage(tc.meta)}
			}
			if tc.structured != "" {
				result.Content = append(result.Content, tool.StructuredContent{Value: json.RawMessage(tc.structured)})
			}
			message := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{
				ToolUseID: "call", Name: boundName, Content: tool.ModelParts(result.Content),
			}})
			ev := &session.Event{Type: session.EventTypeToolResult, Message: &message, Tool: &session.EventTool{
				ID: "call", Name: boundName, Status: "completed", Binding: &binding, Input: map[string]any{"app": app}, Result: &result,
			}}
			var replay session.Event
			raw, err := json.Marshal(session.CloneEvent(ev))
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(raw, &replay); err != nil {
				t.Fatal(err)
			}
			for _, fact := range []*session.Event{ev, &replay} {
				if tc.plugin == "foreign" {
					if title := desktopWorldTitle(fact.Tool); title != "" {
						t.Fatalf("foreign binding was trusted: %s", title)
					}
				} else {
					want := boundName + " · "
					if tc.title != "" {
						want += tc.title + " · "
					}
					want += app
					if title := desktopWorldTitle(fact.Tool); title != want {
						t.Fatalf("title = %q, want %q", title, want)
					}
				}
				updates, err := ProjectEvent(fact)
				if err != nil || len(updates) != 1 {
					t.Fatalf("projected updates = %#v, %v", updates, err)
				}
				update := updates[0].(eventstream.ToolCallUpdate)
				if tc.structured == "" && len(update.Content) != 2 {
					t.Fatalf("independent text and image missing: %+v", update.Content)
				}
				wire, err := json.Marshal(update)
				if err != nil || strings.Contains(string(wire), desktopWorldActionSummaryKey) || strings.Contains(string(wire), "host_metadata") {
					t.Fatalf("host metadata leaked to Control wire: %s, %v", wire, err)
				}
			}
		})
	}
}
