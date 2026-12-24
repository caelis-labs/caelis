package acppermission_test

import (
	"testing"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/acppermission"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestPermissionWireRoundTripPreservesLocationsAndWithholdsWhenSensitive(t *testing.T) {
	t.Parallel()

	line := 42
	title := "Search repository with rg"
	kind := eventstream.ToolKindSearch
	wireIn := eventstream.RequestPermissionRequest{
		SessionID: "session-acp-1",
		ToolCall: eventstream.ToolCallUpdate{
			SessionUpdate: eventstream.UpdateToolCallInfo,
			ToolCallID:    "call-rg-1",
			Title:         &title,
			Kind:          &kind,
			RawInput:      map[string]any{"command": "rg guardian_prompt app/gatewayapp"},
			Locations:     []eventstream.ToolCallLocation{{Path: " app/gatewayapp/guardian_prompt.go ", Line: &line}},
		},
		Options: []acpsdk.PermissionOption{
			{OptionId: "allow_once", Name: "Allow once", Kind: acpsdk.PermissionOptionKindAllowOnce},
			{OptionId: "reject_once", Name: "Reject", Kind: acpsdk.PermissionOptionKindRejectOnce},
		},
	}

	decoded, err := acppermission.DecodePermissionRequest(wireIn)
	if err != nil {
		t.Fatalf("DecodePermissionRequest() error = %v", err)
	}
	wireOut, err := acppermission.EncodePermissionRequest(session.SessionRef{SessionID: "session-acp-1"}, decoded, nil)
	if err != nil {
		t.Fatalf("EncodePermissionRequest() error = %v", err)
	}
	if len(wireOut.ToolCall.Locations) != 1 ||
		wireOut.ToolCall.Locations[0].Path != " app/gatewayapp/guardian_prompt.go " ||
		wireOut.ToolCall.Locations[0].Line == nil || *wireOut.ToolCall.Locations[0].Line != 42 {
		t.Fatalf("round-trip lost ACP tool locations: %#v", wireOut.ToolCall.Locations)
	}

	// Sensitive or opaque independent permissions must withhold locations in
	// display/wire encoding just like title, rawInput, rawOutput, and content.
	sensitive := session.CloneProtocolApproval(*decoded)
	sensitive.Context = &session.PermissionContext{Title: "Sensitive"}
	sensitive.Subject = &session.ApprovalSubject{Kind: "opaque", SensitiveInput: true}
	encodedSensitive, err := acppermission.EncodePermissionRequest(session.SessionRef{SessionID: "session-acp-1"}, &sensitive, nil)
	if err != nil {
		t.Fatalf("EncodePermissionRequest(sensitive) error = %v", err)
	}
	if len(encodedSensitive.ToolCall.Locations) != 0 {
		t.Fatalf("sensitive display encoding leaked tool locations: %#v", encodedSensitive.ToolCall.Locations)
	}
}
