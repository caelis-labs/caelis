package toolpolicy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/policy/presets"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func sourceConsentFixture(t *testing.T) (Mode, policy.ToolContext) {
	t.Helper()
	input := policyFixture(t, "tasks")
	input.Call.Name, input.Tool.Name = "caelis_bot__tasks", "caelis_bot__tasks"
	input.Call.Input = json.RawMessage(`{"request":{"type":"stop","id":"owned"}}`)
	fingerprint := strings.Repeat("a", 64)
	input.Tool.Metadata[mcp.MetadataPluginID] = "application"
	input.Tool.Metadata[mcp.MetadataServer] = "caelis_bot"
	input.Tool.Metadata[mcp.MetadataSourceFingerprint] = fingerprint
	input.Tool.Metadata["readOnlyHint"] = true
	mode := Mode{Base: presets.WorkspaceWriteMode(), Authority: "owner", MCPSourceConsents: func(id, server string) []sessionprofile.MCPSourceConsent {
		if id != "s" || server != "caelis_bot" {
			return nil
		}
		return []sessionprofile.MCPSourceConsent{
			{Tool: "tasks", SourceFingerprint: fingerprint, Scope: "operations", OperationPath: "request.type", Operations: []string{"read", "stop"}},
			{Tool: "models", SourceFingerprint: strings.Repeat("b", 64), Scope: "tool"},
		}
	}}
	return mode, input
}

func TestMCPSourceConsentExactOperation(t *testing.T) {
	mode, input := sourceConsentFixture(t)
	for _, args := range []string{
		`{}`, `{"type":"stop"}`, `{"request":{}}`, `{"request":null}`, `{"request":"stop"}`,
		`{"request":{"type":null}}`, `{"request":{"type":true}}`, `{"request":{"type":1}}`, `{"request":{"type":["read"]}}`,
		`{"request":{"type":"STOP"}}`, `{"request":{"type":" stop"}}`, `{"request":{"type":"start"}}`,
		`{"request":{"type":"start","ty\u0070e":"stop"}}`, `{"request":{"type":"stop","Type":"start"}}`,
		`{"request":{"type":"start"},"request":{"type":"stop"}}`, `{"Request":{},"request":{"type":"read"}}`,
		`{"request.type":"stop"}`, `{"request.type":"start","request":{"type":"stop"}}`, `{"type":"create","request":{"type":"read"}}`,
	} {
		input.Call.Input = json.RawMessage(args)
		decision, err := mode.DecideTool(t.Context(), input)
		if err != nil || decision.Action != policy.ActionAskApproval || decision.Authorization == nil {
			t.Errorf("%s: expected ordinary source approval, got %+v, %v", args, decision, err)
		}
	}
	if mcpOperation([]byte(`{"request":{"type":"read"}} {}`), "request.type") != "" {
		t.Fatal("trailing JSON matched")
	}
}

func TestMCPSourceConsentRequiresExactHostBinding(t *testing.T) {
	for name, mutate := range map[string]func(*Mode, *policy.ToolContext){
		"no declaration":   func(m *Mode, _ *policy.ToolContext) { m.MCPSourceConsents = nil },
		"another session":  func(_ *Mode, in *policy.ToolContext) { in.Session.SessionID = "other" },
		"plugin":           func(_ *Mode, in *policy.ToolContext) { in.Tool.Metadata[mcp.MetadataPluginID] = "caelis_bot" },
		"workspace":        func(_ *Mode, in *policy.ToolContext) { in.Tool.Metadata[mcp.MetadataPluginID] = "configured" },
		"old name":         func(_ *Mode, in *policy.ToolContext) { in.Tool.Metadata[mcp.MetadataServer] = "bot" },
		"different remote": func(_ *Mode, in *policy.ToolContext) { in.Tool.Metadata[mcp.MetadataTool] = "delegate" },
		"different call":   func(_ *Mode, in *policy.ToolContext) { in.Call.Name = "caelis_bot__schedule_update" },
		"changed binding": func(_ *Mode, in *policy.ToolContext) {
			in.Tool.Metadata[mcp.MetadataSourceFingerprint] = strings.Repeat("b", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mode, input := sourceConsentFixture(t)
			mutate(&mode, &input)
			if decision, err := mode.DecideTool(t.Context(), input); err != nil || decision.Action != policy.ActionAskApproval {
				t.Fatalf("decision = %+v, %v", decision, err)
			}
		})
	}
}

func TestMCPSourceConsentPreservesBaseDecision(t *testing.T) {
	for _, action := range []policy.Action{policy.ActionAllow, policy.ActionDeny, policy.ActionAskApproval} {
		mode, input := sourceConsentFixture(t)
		checked := false
		mode.Base = policy.NamedMode{ID: policy.ProfileWorkspaceWrite, Decide: func(context.Context, policy.ToolContext) (policy.Decision, error) {
			d := policy.Decision{Action: action, Reason: "independent policy", Validate: func(context.Context, string) (func(), error) {
				checked = true
				return nil, nil
			}}
			if action == policy.ActionAskApproval {
				d.Approval = &session.ProtocolApproval{Options: []session.ProtocolApprovalOption{{ID: "specific", Kind: "allow_once"}, {ID: "cancel", Kind: "reject_once"}}}
			}
			return d, nil
		}}
		d, err := mode.DecideTool(t.Context(), input)
		if err != nil || d.Action != action || d.Reason != "independent policy" || d.Authorization != nil || d.Validate == nil {
			t.Fatalf("%s: base decision changed: %+v, %v", action, d, err)
		}
		if action == policy.ActionAskApproval && (d.Approval == nil || d.Approval.Options[0].ID != "specific") {
			t.Fatal("independent approval replaced")
		}
		if _, err := d.Validate(t.Context(), ""); err != nil || !checked {
			t.Fatalf("base dispatch check lost: %v", err)
		}
	}
}
