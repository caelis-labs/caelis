package tuiapp

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
)

func TestCommandWorkdirFailureRendersResolvedDirectory(t *testing.T) {
	cwd := t.TempDir()
	backend, err := host.New(host.Config{CWD: cwd})
	if err != nil {
		t.Fatal(err)
	}
	run, err := shell.NewRunCommand(shell.RunCommandConfig{Runtime: backend})
	if err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"command": "git status --short", "workdir": "missing"}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := run.Call(t.Context(), tool.Call{ID: "command", Name: shell.RunCommandToolName, Input: raw})
	if err != nil {
		t.Fatal(err)
	}
	data, ok := result.Structured()
	if !ok {
		t.Fatalf("expected structured RunCommand output: %#v", result)
	}
	var output map[string]any
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	if output["error_code"] != "invalid_input" || output["system_hint"] != nil {
		t.Fatalf("unexpected RunCommand diagnostics: %#v", output)
	}

	start := &session.Event{Type: session.EventTypeToolCall, SessionID: "fixture", Visibility: session.VisibilityMirror, Tool: &session.EventTool{ID: "command", Name: shell.RunCommandToolName, Status: "pending", Input: input}}
	end := session.CloneEvent(start)
	end.Type = session.EventTypeToolResult
	end.Tool.Status = "failed"
	end.Tool.Output = output
	m, block := groupedCanonicalModel(t, []*session.Event{start, end}, "main", true)
	plain := joinRenderedVisible(block.Render(m.blockRenderContext(200)))
	if !strings.Contains(plain, strconv.Quote(filepath.Join(cwd, "missing"))) || !strings.Contains(plain, "Command did not start.") || strings.Contains(plain, "fork/exec") {
		t.Fatal(plain)
	}
	t.Log(plain)
}
