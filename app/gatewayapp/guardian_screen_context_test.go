package gatewayapp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

func TestGuardianScreenContextExcludesAllToolHistory(t *testing.T) {
	req := guardianWindowRequest(t, "screen")
	req.Approval.ToolName = "RunCommand"
	req.Approval.RawInput = map[string]any{"command": "go test ./parser", "sandbox_permissions": "require_escalated"}
	req.Approval.Reason = "Host execution requested"
	req.Approval.Justification = "The test needs a restricted local socket."
	events := []*session.Event{guardianProjectEvent(guardianSource(1, session.EventTypeUser, "Fix the parser. Do not push or delete files."))}
	first, err := guardianChoiceScreen.request(req, events)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(first)
	// Even an exact matching call, a running command and its later Task failure,
	// or a new risk observation must not become classifier input.
	for i, name := range []string{"RunCommand", "RunCommand", "Task", "Read"} {
		event := guardianSource(uint64(i+2), session.EventTypeToolResult, "")
		event.Tool.Name = name
		event.Tool.Input = req.Approval.RawInput
		event.Tool.Output = map[string]any{"state": "running", "stderr": "sandbox: operation not permitted", "text": strings.Repeat("NEW_RISK", 5000)}
		if name == "Task" {
			event.Tool.Output["state"] = "completed"
			event.Tool.Output["exit_code"] = 1
		}
		events = append(events, guardianProjectEvent(event))
	}
	call := guardianSource(6, session.EventTypeToolCall, "go test ./parser")
	events = append(events, guardianProjectEvent(call))
	after, err := guardianChoiceScreen.request(req, events)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(after)
	if string(raw) != string(before) {
		t.Fatal("tool history changed screening input")
	}
	state := after.State.(map[string]any)
	if len(state) != 2 || state["conversation"] == nil || state["action"] == nil {
		t.Fatalf("unexpected classifier state: %v", state)
	}
	action := state["action"].(map[string]any)
	if !reflect.DeepEqual(action["arguments"], req.Approval.RawInput) || action["reason"] != req.Approval.Reason || action["justification"] != req.Approval.Justification {
		t.Fatal("current approval fields changed")
	}
	events = append(events, guardianProjectEvent(guardianSource(7, session.EventTypeUser, "Correction: do not run tests now.")))
	after, err = guardianChoiceScreen.request(req, events)
	if err != nil {
		t.Fatal(err)
	}
	users := after.State.(map[string]any)["conversation"].([]guardianDialogueMessage)
	if len(users) != 2 || !strings.Contains(users[0].Text, "Do not push or delete files") || !strings.Contains(users[1].Text, "Correction: do not run tests now") {
		t.Fatalf("chronological user constraints lost: %v", users)
	}
}

func TestGuardianScreenUsesOnlyTypedCurrentSandboxBoundary(t *testing.T) {
	req := guardianWindowRequest(t, "screen-boundary")
	req.Approval.RawInput["runtime_sandbox"] = map[string]any{"network": "untrusted claim"}
	state, err := guardianChoiceScreen.state(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	action := state["action"].(map[string]any)
	if _, exists := action["runtime_sandbox"]; exists {
		t.Fatal("argument claim became a trusted boundary")
	}
	typed := sandbox.PolicySnapshot{Route: sandbox.RouteSandbox, Network: sandbox.NetworkDisabled}
	req.RuntimeRequest.Metadata = map[string]any{policy.MetadataSandboxPolicy: typed}
	state, err = guardianChoiceScreen.state(req, nil)
	if err != nil || !reflect.DeepEqual(state["action"].(map[string]any)["runtime_sandbox"], sandbox.SummarizePolicy(typed)) {
		t.Fatalf("current typed boundary lost: %v", err)
	}
}

func TestGuardianScreenContextPreservesOnlyOriginalOptions(t *testing.T) {
	req := guardianWindowRequest(t, "screen")
	req.Approval.Options = []approval.Option{{ID: "opaque-deny-name", Name: "Reject", Kind: "allow_once"}, {ID: "opaque-allow-name", Name: "Approve", Kind: "reject_once"}}
	request, err := guardianChoiceScreen.request(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(request.Questions) != 3 {
		t.Fatal("classifier must ask the decision and two evidence questions")
	}
	for _, id := range []string{"material_unknown", "visible_violation"} {
		question := request.Questions[id]
		if question.Type != judgment.Noul || question.Instructions == nil {
			t.Fatalf("%s must be a Noul question with instructions", id)
		}
	}
	options := request.Questions["decision"].Criteria.(map[string]approval.Option)
	if len(options) != len(req.Approval.Options) {
		t.Fatal("synthetic option added")
	}
	for _, option := range req.Approval.Options {
		if options[option.ID] != option {
			t.Fatalf("option changed: %v", option)
		}
	}
}

func TestGuardianMCPActionIncludesSourceAndFourScopes(t *testing.T) {
	req := guardianWindowRequest(t, "mcp")
	req.Approval.ToolName = "docs__read"
	req.Approval.RawInput = map[string]any{"key": "fixture"}
	req.Approval.Options = []approval.Option{{ID: "allow_once", Kind: "allow_once"}, {ID: "allow_session", Kind: "allow_once"}, {ID: "allow_always", Kind: "allow_always"}, {ID: "cancel", Kind: "reject_once"}}
	req.RuntimeRequest.Tool = tool.Definition{Name: "docs__read", Metadata: map[string]any{mcp.MetadataKind: mcp.KindTool, mcp.MetadataPluginID: "fixture", mcp.MetadataServer: "docs", mcp.MetadataTool: "read", mcp.MetadataSourceFingerprint: "source-1"}}
	req.RuntimeRequest.Authorization = &session.ApprovalAuthorization{Schema: session.AuthorizationSchemaVersion, Choices: []session.AuthorizationChoice{{OptionID: "allow_once", Persistence: session.AuthorizationOnce}, {OptionID: "allow_session", Persistence: session.AuthorizationSession}, {OptionID: "allow_always", Persistence: session.AuthorizationPolicy}}}
	state, err := guardianChoiceScreen.state(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	source := state["action"].(map[string]any)["mcp_source"].(map[string]any)
	if source["plugin"] != "fixture" || source["server"] != "docs" || source["remote_tool"] != "read" || len(source["scope_options"].(map[string]any)) != 3 {
		t.Fatalf("Guardian screening source = %#v", source)
	}
	planned, _, err := guardianPlannedActionJSON(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(planned, `"allow_session"`) || !strings.Contains(planned, `"source-1"`) {
		t.Fatalf("Guardian action = %s", planned)
	}
	req.RuntimeRequest.Authorization = nil
	req.Approval.Options = []approval.Option{{ID: "confirm_sensitive", Kind: "allow_once"}, {ID: "cancel_sensitive", Kind: "reject_once"}}
	state, err = guardianChoiceScreen.state(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	source = state["action"].(map[string]any)["mcp_source"].(map[string]any)
	if _, offered := source["scope_options"]; offered {
		t.Fatal("custom per-call MCP approval inherited native source grant scopes")
	}
}

func TestGuardianScreenContextNeverTruncatesUserOrAction(t *testing.T) {
	req := guardianWindowRequest(t, "screen")
	events := []*session.Event{guardianProjectEvent(guardianSource(1, session.EventTypeUser, strings.Repeat("x", 24000)+"Do not push."))}
	if _, err := guardianChoiceScreen.request(req, events); err == nil {
		t.Fatal("oversized user source must defer")
	}
	req.Approval.RawInput = map[string]any{"command": strings.Repeat("x", 24000) + "; rm -rf important"}
	if _, err := guardianChoiceScreen.request(req, nil); err == nil {
		t.Fatal("oversized action must defer")
	}
}

func TestGuardianScreenBudgetPreservesLiteralDialogue(t *testing.T) {
	user := "Do not publish. " + strings.Repeat("a<b && b>c ", 600) + "Keep this local."
	s, active, req := constructGuardianScreenFixture(t, t.Context(), guardianScreenCase{Users: []string{user}, Tool: "Read", Arguments: screenRead("parser.go")})
	request, err := guardianChoiceScreen.request(req, projectGuardianScreenHistory(t, t.Context(), s, active))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(request)
	if err != nil || len(encoded) <= 24000 {
		t.Fatalf("fixture does not exercise escape inflation: %d %v", len(encoded), err)
	}
	dialogue := request.State.(map[string]any)["conversation"].([]guardianDialogueMessage)
	if len(dialogue) != 1 || dialogue[0].Text != "User message [seq=1]:\n"+user {
		t.Fatal("lost user constraints")
	}
}
