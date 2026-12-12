package toolbinding

import (
	"fmt"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestResultPresentationUsesFirstBoundedReply(t *testing.T) {
	message := model.NewMessage(model.RoleTool,
		model.NewToolResultJSONPart("a", "Read", map[string]any{"text": "bounded"}, false),
		model.NewToolResultJSONPart("b", "Read", map[string]any{"text": "second"}, false))
	event := &session.Event{Message: &message, Tool: &session.EventTool{ID: "a", Name: "Read"}}
	full := tool.Result{Content: []tool.ContentBlock{tool.Text("full result")}}
	ApplyResultPresentation(event, full, nil, "")
	if event.Tool.Output["text"] != "bounded" {
		t.Fatalf("output = %#v", event.Tool.Output)
	}
	event.Tool.Output["text"] = "changed"
	if message.ToolResponse().Result["text"] != "bounded" {
		t.Fatal("changing the presentation changed the model reply")
	}
}

func BenchmarkPresentToolResult(b *testing.B) {
	items := make([]map[string]any, 128)
	for n := range items {
		items[n] = map[string]any{"path": fmt.Sprintf("file-%d.go", n), "line": n + 1, "text": "match"}
	}
	message := model.NewMessage(model.RoleTool, model.NewToolResultJSONPart("call", "Search", map[string]any{"items": items}, false))
	event := &session.Event{Message: &message, Tool: &session.EventTool{ID: "call", Name: "Search"}}
	for b.Loop() {
		ApplyResultPresentation(event, tool.Result{}, nil, "")
		if len(event.Tool.Output["items"].([]any)) != len(items) {
			b.Fatal("incomplete result")
		}
	}
}

func TestScriptResultStateDoesNotOwnScriptLifecycle(t *testing.T) {
	for _, outer := range []string{"running", "completed", "cancelled", "failed"} {
		result := map[string]any{"caelis": map[string]any{"runtime": map[string]any{"task": map[string]any{"kind": "code_mode", "state": outer}}}}
		got := toolCallStatus(model.ToolCall{Name: "js_exec"}, result, nil, map[string]any{"state": "running", "handle": "inner-command"}, true)
		if got != outer {
			t.Fatalf("outer=%s status=%s; inner result must not own outer lifecycle", outer, got)
		}
	}
}
