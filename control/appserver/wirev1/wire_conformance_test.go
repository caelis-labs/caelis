package wirev1

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/agentbinding"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/wirev1/generated"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/control/workspacetrust"
	jsonschema "github.com/google/jsonschema-go/jsonschema"
)

func TestProductionRequestAndResponseJSONConformsToOpenAPI(t *testing.T) {
	revision := uint64(7)
	base := appserver.WriteBase{OperationID: "operation-1", SessionID: "session-1", ExpectedRevision: &revision, ExpectedControllerEpoch: "epoch-1"}
	target := appserver.TurnTarget{HandleID: "handle-1", RunID: "run-1", TurnID: "turn-1"}
	contentParts := []model.ContentPart{
		{Type: model.ContentPartText, Text: "hello "},
		{Type: model.ContentPartImage, MimeType: "image/png", Data: "aW1n", FileName: "shot.png"},
	}
	requests := map[string]any{
		"ShellRequest":            appserver.ShellRequest{Workspace: "/workspace", Command: "exit 7"},
		"CreateSessionRequest":    appserver.CreateSessionRequest{WriteBase: base, PreferredSessionID: "session-1", WorkspaceKey: "workspace-1", CWD: "/tmp/workspace", Title: "Session", Metadata: map[string]any{"source": "test"}},
		"CloseSessionRequest":     appserver.CloseSessionRequest{WriteBase: base},
		"SessionInterruptRequest": appserver.SessionInterruptRequest{WriteBase: base, Reason: "stop"},
		"PromptRequest":           appserver.PromptRequest{WriteBase: base, Input: "hello", DisplayInput: "hello", ContentParts: contentParts},
		"SteerRequest":            appserver.SteerRequest{WriteBase: base, Target: target, ContentParts: contentParts},
		"CancelRequest":           appserver.CancelRequest{WriteBase: base, Target: target, Reason: "stop"},
		"ResolveApprovalRequest":  appserver.ResolveApprovalRequest{WriteBase: base, Target: target, ApprovalRequestID: "approval-1", Outcome: "selected", OptionID: string(acpsdk.PermissionOptionKindAllowOnce), Approved: true},
		"SessionModeRequest":      appserver.SessionModeRequest{WriteBase: base, Mode: "manual"},
		"SessionModelRequest": appserver.SessionModelRequest{
			WriteBase: base, Model: "mimo", ReasoningEffort: "high",
		},
		"SessionControllerModeRequest": appserver.SessionControllerModeRequest{WriteBase: base, Mode: "code"},
		"SessionPresentationModeRequest": appserver.SessionPresentationModeRequest{
			WriteBase: base, Mode: "focus",
		},
		"SessionPresentationConfigRequest": appserver.SessionPresentationConfigRequest{
			WriteBase: base, ConfigID: "tone", Value: "quiet",
		},
		"SandboxRequest": appserver.SandboxRequest{
			WriteBase: appserver.WriteBase{OperationID: "sandbox-operation-1", ExpectedRevision: &revision}, Backend: "host",
		},
		"SandboxRepairTargetRequest": appserver.SandboxRequest{
			WriteBase:       appserver.WriteBase{OperationID: "sandbox-repair-1", ExpectedRevision: &revision},
			RepairWorkspace: &session.WorkspaceRef{Key: "workspace-1", CWD: "/tmp/workspace"},
		},
		"WorkspaceTrustRequest": appserver.WorkspaceTrustRequest{
			WriteBase:    appserver.WriteBase{OperationID: "workspace-trust-operation-1", ExpectedRevision: &revision},
			WorkspaceKey: "workspace-1", CWD: "/tmp/workspace", TrustLevel: workspacetrust.Trusted,
		},
		"BindAgentBindingRequest": appserver.BindAgentBindingRequest{
			WriteBase: appserver.WriteBase{OperationID: "agent-binding-operation-1", ExpectedRevision: &revision},
			Binding:   agentbinding.Binding{Handle: agentbinding.HandleOrbit, ProfileID: "provider:mimo", Effort: "high"},
		},
		"ResetAgentBindingRequest": appserver.ResetAgentBindingRequest{
			WriteBase: appserver.WriteBase{OperationID: "agent-binding-reset-operation-1", ExpectedRevision: &revision},
			Handle:    agentbinding.HandleOrbit,
		},
		"CreateAgentRoleRequest": appserver.CreateAgentRoleRequest{
			WriteBase: appserver.WriteBase{OperationID: "agent-role-create-operation-1", ExpectedRevision: &revision},
			Role:      agentbinding.Role{Handle: "research", Description: "Investigate unfamiliar systems."},
			Binding:   agentbinding.Binding{ProfileID: "provider:mimo", Effort: "high"},
		},
		"DeleteAgentRoleRequest": appserver.DeleteAgentRoleRequest{
			WriteBase: appserver.WriteBase{OperationID: "agent-role-delete-operation-1", ExpectedRevision: &revision},
			Handle:    "research",
		},
		"AgentBindingSetRequest": appserver.AgentBindingSetRequest{
			WriteBase: appserver.WriteBase{OperationID: "agent-binding-set-operation-1", ExpectedRevision: &revision},
			SetName:   "baseline",
		},
		"CompletionRequest": appserver.CompletionRequest{
			SessionID: "session-1", WorkspaceKey: "workspace-1", CWD: "/tmp/workspace",
			Surface: "tui", Query: "read", Command: "model", Name: "review", Limit: 10,
		},
	}
	for name, request := range requests {
		t.Run("request/"+name, func(t *testing.T) { validateWireValue(t, name, request) })
	}
	t.Run("request/SessionModelClearRequest", func(t *testing.T) {
		validateWireValue(t, "SessionModelRequest", appserver.SessionModelRequest{WriteBase: base, Clear: true})
	})

	validateWireValue(t, "ShellRequest", appserver.ShellRequest{Workspace: "/workspace", Command: "exit 0"})
	validateWireValue(t, "ShellResult", appserver.ShellResult{Location: "sandbox", Backend: "seatbelt"})
	for _, outcome := range []appserver.Outcome{
		appserver.OutcomeAccepted, appserver.OutcomeCommitted, appserver.OutcomeConflicted,
		appserver.OutcomeRejected, appserver.OutcomeUnknown,
	} {
		t.Run("response/CommandResult/"+string(outcome), func(t *testing.T) {
			validateWireValue(t, "CommandResult", appserver.CommandResult{
				OperationID: "operation-1", Outcome: outcome, SessionID: "session-1", Revision: 8, Target: target, Detail: "detail",
				ErrorCode: errorcode.FailedPrecondition, ErrorKind: appserver.ErrorKindSessionClosed,
			})
		})
	}
	validateWireValue(t, "AgentBindingStatus", agentbinding.Status{
		ConfigurationRevision: &revision, Handles: []agentbinding.HandleStatus{},
		Targets: []modelprofile.ModelProfile{}, Sets: []agentbinding.BindingSetStatus{},
	})
	validateWireValue(t, "ErrorResponse", map[string]any{
		"error": "invalid request", "code": errorcode.FailedPrecondition, "kind": appserver.ErrorKindSessionClosed,
	})
	validateWireValue(t, "SessionList", appserver.SessionList{RunningSessionIDs: []string{"session-1"}, Sessions: []session.SessionSummary{{
		SessionRef: session.SessionRef{AppName: "caelis", UserID: "owner", SessionID: "session-1", WorkspaceKey: "workspace-1"},
		CWD:        "/tmp/workspace", Title: "Session", UpdatedAt: time.Unix(100, 0).UTC(), Metadata: map[string]any{"source": "test"},
	}}})
	state := appserver.SessionState{
		ProtocolVersion: 1, EnvelopeVersion: appserver.EnvelopeVersion, APIVersion: appserver.HTTPAPIVersion,
		SessionID: "session-1", Revision: 8,
		Run: appserver.RunState{}, Controller: session.ControllerBinding{
			Kind: session.ControllerKindACP,
			Placement: placement.Placement{
				Kind: placement.KindAgent, ProfileID: "acp:codex:main", Agent: "codex", Model: "main",
				ReasoningEffort: "high", ReasoningEffortConfigID: "effort",
				SessionConfigValues: map[string]string{"effort": "high"},
				ConfigFingerprint:   "sha256:config", Fingerprint: "sha256:placement",
			},
		}, Approval: appserver.ApprovalState{},
		Capabilities: appserver.ClientCapabilities{CaelisTerminalStream: true},
	}
	validateWireValue(t, "SessionState", state)
	validateWireValue(t, "ModelProfile", modelprofile.ModelProfile{ID: "provider:jev", Judgment: true, Backend: modelprofile.Backend{Provider: &modelprofile.ProviderBackend{ModelConfigID: "jev"}}, Effort: modelprofile.EffortCapability{DefaultEffort: "none", Choices: []modelprofile.EffortChoice{{Canonical: "none"}}}})
	validateWireValue(t, "StatusSnapshot", controlstatus.StatusSnapshot{
		Configuration: controlstatus.StatusConfiguration{Revision: math.MaxUint64, WorkspaceTrust: workspacetrust.Unknown},
		Usage: controlstatus.StatusUsage{
			TotalTokens: 42, ContextWindowTokens: 200000,
			ContextUsageAvailable: true, ContextUsageReplace: true, ContextUsageControllerEpoch: "epoch-1",
		},
	})
	validateWireValue(t, "MCPServerSnapshot", appserver.MCPServerSnapshot{
		Name: "documents", Status: "running", Tools: []string{"lookup"},
		ToolDetails: []mcp.MCPToolDetail{{Name: "lookup", Description: "Look up a document"}},
	})
}

func TestStatusConfigurationRevisionWireRoundTrip(t *testing.T) {
	want := controlstatus.StatusSnapshot{
		Configuration: controlstatus.StatusConfiguration{Revision: math.MaxUint64, WorkspaceTrust: workspacetrust.Unknown},
		Usage: controlstatus.StatusUsage{
			TotalTokens: 42, ContextWindowTokens: 200000,
			ContextUsageAvailable: true, ContextUsageReplace: true, ContextUsageControllerEpoch: "epoch-1",
		},
	}
	raw, err := Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"revision":"18446744073709551615"`)) {
		t.Fatalf("wire JSON = %s, want decimal string revision", raw)
	}
	var got controlstatus.StatusSnapshot
	if err := Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %#v, want %#v", got, want)
	}
}

func TestSlashArgCandidateModelConfigIDWireRoundTrip(t *testing.T) {
	want := []appserver.SlashArgCandidate{
		{Value: "xiaomi@api-cn/mimo-v2.5-pro", Display: "xiaomi/mimo-v2.5-pro", ModelConfigID: "xiaomi@api-cn/xiaomi/mimo-v2.5-pro"},
		{Value: "acp:codex:default", Display: "Codex — Sol", ModelSelection: &appserver.ModelSelection{
			Efforts: []string{"low", "high"}, Effort: "high", Current: true,
		}},
		{Value: "openai/sol", ModelSelection: &appserver.ModelSelection{
			Efforts: []string{"low", "high"}, Effort: "low", FastSupported: true, Fast: true, ContextWindowTokens: 272000,
		}},
	}
	validateWireValue(t, "SlashArgCandidateList", want)
	raw, err := Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"model_config_id":"xiaomi@api-cn/xiaomi/mimo-v2.5-pro"`)) {
		t.Fatalf("wire JSON = %s, want durable model_config_id", raw)
	}
	var got []appserver.SlashArgCandidate
	if err := Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %#v, want %#v", got, want)
	}
}

func TestStatusConfigurationAllowsMissingWorkspaceTrustRequirement(t *testing.T) {
	var got controlstatus.StatusSnapshot
	if err := Unmarshal([]byte(`{"configuration":{"revision":"0","workspace_trust":"unknown"}}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.Configuration.WorkspaceTrustRequired {
		t.Fatal("missing workspace_trust_required was treated as requested")
	}
}

func TestStatusConfigurationOmitsUnrequestedWorkspaceTrustRequirement(t *testing.T) {
	raw, err := Marshal(controlstatus.StatusSnapshot{Configuration: controlstatus.StatusConfiguration{
		WorkspaceTrust: workspacetrust.Unknown,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"workspace_trust_required"`)) {
		t.Fatalf("ordinary status response exposed preflight field: %s", raw)
	}

	raw, err = Marshal(controlstatus.StatusSnapshot{Configuration: controlstatus.StatusConfiguration{
		WorkspaceTrust: workspacetrust.Unknown, WorkspaceTrustRequired: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"workspace_trust_required":true`)) {
		t.Fatalf("preflight status response omitted requirement: %s", raw)
	}
}

func TestStatusUsageWireAlwaysCarriesTypedReductionIdentity(t *testing.T) {
	raw, err := Marshal(controlstatus.StatusSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range [][]byte{
		[]byte(`"context_usage_available":false`),
		[]byte(`"context_usage_controller_epoch":""`),
		[]byte(`"context_usage_replace":false`),
	} {
		if !bytes.Contains(raw, field) {
			t.Fatalf("wire JSON = %s, want required field %s", raw, field)
		}
	}
	validateWireValue(t, "StatusSnapshot", controlstatus.StatusSnapshot{})
}

func TestEveryProductionEnvelopeVariantConformsToOpenAPI(t *testing.T) {
	text := eventstream.TextContent{Type: "text", Text: "hello"}
	title := "tool"
	configOptionRaw, err := json.Marshal(acpsdk.SessionConfigOptionUpdate{
		SessionUpdate: eventstream.UpdateConfigOption,
		ConfigOptions: []acpsdk.SessionConfigOption{},
	})
	if err != nil {
		t.Fatal(err)
	}
	updates := []eventstream.Update{
		eventstream.ContentChunk{SessionUpdate: eventstream.UpdateUserMessage, Content: text},
		eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, Content: text, MessageID: "message-1"},
		eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentThought, Content: text},
		eventstream.ContentChunk{SessionUpdate: eventstream.UpdateCompact, Content: text},
		eventstream.ToolCall{SessionUpdate: eventstream.UpdateToolCall, ToolCallID: "tool-1", Name: stringPointer("ReadFile"), Title: "Read", Kind: eventstream.ToolKindRead, Status: eventstream.ToolStatusPending},
		eventstream.ToolCallUpdate{SessionUpdate: eventstream.UpdateToolCallInfo, ToolCallID: "tool-1", Name: stringPointer("ReadFile"), Title: &title, Status: stringPointer(eventstream.ToolStatusCompleted)},
		eventstream.PlanUpdate{SessionUpdate: eventstream.UpdatePlan, Entries: []eventstream.PlanEntry{{Content: "Inspect", Status: "completed", Priority: "high"}}},
		eventstream.UsageUpdate{SessionUpdate: eventstream.UpdateUsage, Size: 200000, Used: 42000, Cost: &acpsdk.Cost{Amount: 0.47, Currency: "USD"}},
		eventstream.RawUpdate{SessionUpdate: eventstream.UpdateConfigOption, Raw: configOptionRaw},
		eventstream.RawUpdate{SessionUpdate: "vendor/custom", Raw: json.RawMessage(`{"sessionUpdate":"vendor/custom","value":42,"nested":{"ok":true}}`)},
	}
	for _, update := range updates {
		update := update
		t.Run("session_update/"+update.SessionUpdateType(), func(t *testing.T) {
			envelope := baseEnvelope(eventstream.KindSessionUpdate)
			envelope.Update = update
			validateWireValue(t, "Envelope", envelope)
		})
	}

	agentInput := baseEnvelope(eventstream.KindSessionUpdate)
	agentInput.Update = eventstream.ContentChunk{SessionUpdate: eventstream.UpdateUserMessage, Content: text}
	agentInput.AgentCommunicationSource = &eventstream.ActorIdentity{Kind: "participant", ID: "reviewer-1", Name: "reviewer"}
	validateWireValue(t, "Envelope", agentInput)

	permission := baseEnvelope(eventstream.KindRequestPermission)
	permission.ApprovalRequestID = "approval-1"
	permission.Permission = &eventstream.RequestPermissionRequest{
		SessionID: "session-1",
		ToolCall:  eventstream.ToolCallUpdate{SessionUpdate: eventstream.UpdateToolCallInfo, ToolCallID: "tool-1", Name: stringPointer("ReadFile"), Title: &title},
		Options: []acpsdk.PermissionOption{{
			OptionId: acpsdk.PermissionOptionId(acpsdk.PermissionOptionKindAllowOnce),
			Name:     "Allow once",
			Kind:     acpsdk.PermissionOptionKindAllowOnce,
			Meta: map[string]json.RawMessage{
				"vendor": json.RawMessage(`{"scope":"once"}`),
			},
		}},
	}
	participant := baseEnvelope(eventstream.KindParticipant)
	participant.Participant = &eventstream.Participant{State: "attached"}
	lifecycle := baseEnvelope(eventstream.KindLifecycle)
	lifecycle.Lifecycle = &eventstream.Lifecycle{State: eventstream.LifecycleStateCompleted, StopReason: string(acpsdk.StopReasonEndTurn)}
	communication := baseEnvelope(eventstream.KindAgentCommunication)
	communication.AgentCommunication = &eventstream.AgentCommunication{
		Source: eventstream.ActorIdentity{Kind: "participant", ID: "reviewer-1", Role: "delegated", Name: "reviewer"},
		Text:   "review complete",
	}
	review := baseEnvelope(eventstream.KindApprovalReview)
	review.ApprovalRequestID = "approval-token-1"
	review.ApprovalReview = &eventstream.ApprovalReview{ToolCallID: "tool-1", ItemID: "item-1", Status: "completed", RawInput: map[string]any{"path": "README.md"}}
	failure := baseEnvelope(eventstream.KindError)
	failure.Error = "failed"
	failure.ErrorCode = errorcode.Timeout
	failedTurn := baseEnvelope(eventstream.KindLifecycle)
	failedTurn.Lifecycle = &eventstream.Lifecycle{State: eventstream.LifecycleStateFailed}
	failedTurn.ErrorCode = errorcode.Timeout
	for name, envelope := range map[string]eventstream.Envelope{
		"request_permission":  permission,
		"notice":              noticeEnvelope(),
		"compact_notice":      compactNoticeEnvelope(),
		"participant":         participant,
		"lifecycle":           lifecycle,
		"agent_communication": communication,
		"approval_review":     review,
		"error":               failure,
		"failed_turn":         failedTurn,
	} {
		t.Run(name, func(t *testing.T) { validateWireValue(t, "Envelope", envelope) })
	}
}

func TestSandboxRepairTargetSchema(t *testing.T) {
	target := openAPIValidator(t, "SandboxRepairTargetRequest")
	startup := openAPIValidator(t, "SandboxRequest")
	workspace := map[string]any{"key": "selected", "cwd": "/work/selected"}
	for _, tc := range []struct {
		body                   map[string]any
		addressed, unaddressed bool
	}{
		{map[string]any{}, false, true},
		{map[string]any{"repair_session_id": "selected"}, true, false},
		{map[string]any{"repair_workspace": workspace}, true, false},
		{map[string]any{"repair_session_id": "selected", "repair_workspace": workspace}, false, false},
		{map[string]any{"repair_workspace": map[string]any{"cwd": "/work/selected"}}, false, false},
	} {
		if ok := target.Validate(tc.body) == nil; ok != tc.addressed {
			t.Errorf("target schema accepts %v = %v", tc.body, ok)
		}
		if ok := startup.Validate(tc.body) == nil; ok != tc.unaddressed {
			t.Errorf("startup schema accepts %v = %v", tc.body, ok)
		}
	}
}

func TestRawACPUpdateSchemaRejectsKnownStandardDiscriminator(t *testing.T) {
	validateWireValue(t, "ACPRawUpdate", map[string]any{"sessionUpdate": "vendor/custom", "value": 42})
	validator := openAPIValidator(t, "ACPRawUpdate")
	if err := validator.Validate(map[string]any{"sessionUpdate": eventstream.UpdateToolCall, "vendor": true}); err == nil {
		t.Fatal("ACPRawUpdate accepted a known standard discriminator")
	}
}

func TestEnvelopeSchemaAcceptsCursorlessTerminalResult(t *testing.T) {
	t.Parallel()

	terminal := eventstream.TurnCompleted("handle-1", "run-1", "turn-1", time.Unix(100, 0).UTC())
	terminal.SessionID = "session-1"
	terminal.Delivery = &eventstream.Delivery{Mode: eventstream.DeliveryTransient}
	const resultSeq = 9007199254740993
	eventstream.SetSessionResultSequence(&terminal, resultSeq)
	validateWireValue(t, "Envelope", terminal)

	raw, err := MarshalEnvelope(terminal)
	if err != nil {
		t.Fatal(err)
	}
	var generatedEnvelope generated.Envelope
	if err := json.Unmarshal(raw, &generatedEnvelope); err != nil {
		t.Fatalf("generated Envelope rejected terminal result: %v", err)
	}
	if generatedEnvelope.Cursor != nil || generatedEnvelope.Position != nil {
		t.Fatalf("terminal result became resumable: %#v", generatedEnvelope)
	}
	decoded, err := UnmarshalEnvelope(raw)
	if err != nil || eventstream.TerminalSessionResultSequence(decoded) != resultSeq {
		t.Fatalf("terminal result position did not round trip: %s, %v", raw, err)
	}
}

func TestGeneratedGoEnvelopePreservesRawACPVendorFields(t *testing.T) {
	t.Parallel()

	rawEnvelope := []byte(`{
		"kind":"session/update",
		"cursor":"cursor-1",
		"position":{"durable":{"seq":"1","projection_index":0}},
		"delivery":{"mode":"canonical"},
		"session_id":"session-1",
		"update":{
			"sessionUpdate":"vendor/custom",
			"value":42,
			"nested":{"ok":true},
			"items":["one",2]
		}
	}`)
	var envelope generated.Envelope
	if err := json.Unmarshal(rawEnvelope, &envelope); err != nil {
		t.Fatalf("decode generated Envelope: %v", err)
	}
	encodedEnvelope, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("encode generated Envelope: %v", err)
	}
	assertJSONEquivalent(t, encodedEnvelope, rawEnvelope)

	rawUpdateJSON := []byte(`{"sessionUpdate":"vendor/custom","value":42,"nested":{"ok":true}}`)
	var rawUpdate generated.ACPRawUpdate
	if err := json.Unmarshal(rawUpdateJSON, &rawUpdate); err != nil {
		t.Fatalf("decode generated ACPRawUpdate: %v", err)
	}
	var discriminator struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if err := json.Unmarshal(rawUpdate, &discriminator); err != nil {
		t.Fatalf("inspect generated ACPRawUpdate: %v", err)
	}
	if discriminator.SessionUpdate != "vendor/custom" {
		t.Fatalf("generated ACPRawUpdate sessionUpdate = %v, want vendor/custom", discriminator.SessionUpdate)
	}
	encodedUpdate, err := json.Marshal(rawUpdate)
	if err != nil {
		t.Fatalf("encode generated ACPRawUpdate: %v", err)
	}
	assertJSONEquivalent(t, encodedUpdate, rawUpdateJSON)
}

func assertJSONEquivalent(t *testing.T, got, want []byte) {
	t.Helper()
	gotValue := decodeJSONWithNumbers(t, got)
	wantValue := decodeJSONWithNumbers(t, want)
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON mismatch\ngot:  %s\nwant: %s", got, want)
	}
}

func decodeJSONWithNumbers(t *testing.T, raw []byte) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode JSON: %v\nJSON: %s", err, raw)
	}
	return normalizeJSONNumbers(t, value)
}

func normalizeJSONNumbers(t *testing.T, value any) any {
	t.Helper()
	switch typed := value.(type) {
	case json.Number:
		text := typed.String()
		if !strings.ContainsAny(text, ".eE") {
			if strings.HasPrefix(text, "-") {
				parsed, err := strconv.ParseInt(text, 10, 64)
				if err != nil {
					t.Fatalf("decode JSON integer %q: %v", text, err)
				}
				return parsed
			}
			parsed, err := strconv.ParseUint(text, 10, 64)
			if err != nil {
				t.Fatalf("decode JSON integer %q: %v", text, err)
			}
			return parsed
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil {
			t.Fatalf("decode JSON number %q: %v", text, err)
		}
		return parsed
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = normalizeJSONNumbers(t, item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = normalizeJSONNumbers(t, item)
		}
		return out
	default:
		return value
	}
}

func baseEnvelope(kind eventstream.Kind) eventstream.Envelope {
	return eventstream.Envelope{
		Kind: kind, Cursor: "cursor-1", SessionID: "session-1",
		Position: &eventstream.FeedPosition{Durable: &eventstream.DurableFeedPosition{Seq: 1, ProjectionIndex: 0}},
		Delivery: &eventstream.Delivery{Mode: eventstream.DeliveryCanonical},
	}
}

func noticeEnvelope() eventstream.Envelope {
	envelope := baseEnvelope(eventstream.KindNotice)
	envelope.Notice = "connected"
	return envelope
}

func compactNoticeEnvelope() eventstream.Envelope {
	envelope := baseEnvelope(eventstream.KindNotice)
	envelope.Notice = "Context compacted"
	envelope.NoticeKind = eventstream.NoticeKindCompact
	return envelope
}

func stringPointer(value string) *string { return &value }

func TestApplicationRequestAndResponseJSONConformsToOpenAPI(t *testing.T) {
	profile := sessionprofile.Profile{
		Version: "example-role/1", Model: "configured-model",
		ToolsVersion: "example-tools/1", Execution: "tools-only",
		MCPServers: []sessionprofile.MCPServer{{Name: "documents", Transport: "stdio", Command: "synthetic-mcp", WorkDir: "/tmp"}},
		SkillDirs:  []string{"/tmp/selected-skills"}, SkillRoots: []string{"/tmp/selected-skill"},
		Tools: []sessionprofile.ToolDefinition{{Name: "ExampleLookup", Description: "Look up a key.", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"key": map[string]any{"type": "string"}},
		}}},
	}
	scope := sessionprofile.Scope{PrincipalID: "owner"}
	binding := sessionprofile.Binding{Scope: scope, SessionID: "session-1", Profile: profile, CreationDigest: "sha256:profile"}
	profile.Tools = nil
	childBinding := binding
	childBinding.Child = &sessionprofile.ChildRelation{RootSessionID: "root", ParentSessionID: "parent", Source: sessionprofile.Source{Kind: "authorized_background", OperationID: "original-input", GrantID: "grant", AuthorizedSource: "original-background"}}
	validateWireValue(t, "SessionBinding", childBinding)
	base := appserver.WriteBase{OperationID: "operation-1", SessionID: "session-1"}
	resource := sessionprofile.Resource{ID: "resource-1", SessionID: "session-1", Name: "report", MediaType: "text/plain", Size: 5, SHA256: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"}
	grant := sessionprofile.BackgroundGrant{ID: "grant-1", Scope: scope, SessionID: "session-1", Source: "authorized-timer-42", AuthorizationOperationID: "user-opt-in-42"}
	model := "configured-model"
	nativeTools := []string{"Read", "Bash"}
	emptyTools := []sessionprofile.ToolDefinition{}
	fingerprint := strings.Repeat("b", 64)
	profile.MCPServers[0].SourceConsents = []sessionprofile.MCPSourceConsent{
		{Tool: "lookup", SourceFingerprint: fingerprint, Scope: "tool"},
		{Tool: "jobs", SourceFingerprint: strings.Repeat("c", 64), Scope: "operations", OperationPath: "request.type", Operations: []string{"stop", "status"}},
	}
	services := profile.MCPServers
	dirs := []string{"/tmp/selected-skills"}
	roots := []string{"/tmp/selected-skill"}
	for name, value := range map[string]any{
		"CreateSessionRequest":  appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-1"}, Profile: &profile},
		"PromptRequest":         appserver.PromptRequest{WriteBase: base, Input: "Hello", SourceKind: "user"},
		"SessionBinding":        binding,
		"SessionChildRelation":  sessionprofile.ChildRelation{RootSessionID: "root", ParentSessionID: "parent", ParentTaskID: "task", Source: sessionprofile.Source{Kind: "user", OperationID: "original-input"}},
		"CommandResult":         appserver.CommandResult{OperationID: "operation-1", Outcome: appserver.OutcomeUnknown},
		"SessionToolCall":       sessionprofile.Call{ID: "receipt-1", CallContext: sessionprofile.CallContext{Scope: scope, SessionID: "session-1", TurnID: "turn-1", ItemID: "item-1", CallID: "native-call-1", ToolsVersion: profile.ToolsVersion, ConfigurationRevision: 7, Source: sessionprofile.Source{Kind: "user", OperationID: "prompt-1"}}, Name: "ExampleLookup", Arguments: json.RawMessage(`{"key":"example"}`), State: "cancelled"},
		"SessionToolCallResult": sessionprofile.CallResult{Outcome: "succeeded", Content: json.RawMessage(`{"found":true}`)},
		"SessionConfiguration": sessionprofile.Configuration{
			SessionID: "session-1", Revision: 7, Profile: profile,
			LastRequest: &sessionprofile.RequestConfiguration{Revision: 7, RequestID: "operation-1", TurnID: "turn-1"},
		},
		"SessionMCPStatus": sessionprofile.MCPStatus{
			SessionID: "session-1", ConfigurationRevision: "7",
			Servers: []sessionprofile.MCPServerStatus{{Name: "documents", Status: "running", Tools: []string{"lookup"}, ToolDetails: []mcp.MCPToolDetail{{Name: "lookup", Description: "Look up a document", SourceFingerprint: fingerprint}}}},
			Skills:  []sessionprofile.SkillStatus{{Path: "/tmp/selected-skills", Kind: "directory", Status: "ready"}, {Path: "/tmp/selected-skill", Kind: "skill", Name: "selected-skill", Status: "failed", Warning: "synthetic metadata failure"}},
		},
		"UpdateSessionConfigurationRequest": sessionprofile.UpdateConfigurationRequest{
			OperationID: "update-1", ExpectedConfigurationRevision: 7,
			Patch: sessionprofile.ConfigurationPatch{Model: &model, NativeTools: &nativeTools, Tools: &emptyTools, MCPServers: &services, SkillDirs: &dirs, SkillRoots: &roots},
		},
		"SessionBackgroundGrant":              grant,
		"SessionBackgroundGrantList":          []sessionprofile.BackgroundGrant{grant},
		"CreateSessionBackgroundGrantRequest": sessionprofile.BackgroundGrantRequest{OperationID: "grant-op", Source: "authorized-timer-42", AuthorizationOperationID: "user-opt-in-42"},
		"SessionResourceRequest":              appserver.SessionResourceRequest{WriteBase: base, Name: "report", MediaType: "text/plain", Data: []byte("hello"), SHA256: resource.SHA256},
		"SessionResource":                     resource,
		"SessionResourceContent":              appserver.SessionResourceContent{Resource: resource, Data: []byte("hello")},
	} {
		t.Run(name, func(t *testing.T) { validateWireValue(t, name, value) })
	}
	for _, tools := range [][]sessionprofile.ToolDefinition{nil, {}} {
		profile.Tools = tools
		validateWireValue(t, "CreateSessionRequest", appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "no-callbacks"}, Profile: &profile})
		binding.Profile = profile
		validateWireValue(t, "SessionBinding", binding)
	}
	t.Run("PromptRequest/authorized_background", func(t *testing.T) {
		validateWireValue(t, "PromptRequest", appserver.PromptRequest{
			WriteBase: base, Input: "Run the scheduled task.",
			SourceKind: "authorized_background", GrantID: "grant-1",
		})
	})
}

func validateWireValue(t *testing.T, schemaName string, value any) {
	t.Helper()
	raw, err := Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", schemaName, err)
	}
	instance := decodeJSONWithNumbers(t, raw)
	if err := openAPIValidator(t, schemaName).Validate(instance); err != nil {
		t.Fatalf("%s wire does not conform: %v\nJSON: %s", schemaName, err, raw)
	}
}

func openAPIValidator(t *testing.T, schemaName string) *jsonschema.Resolved {
	t.Helper()
	data, err := os.ReadFile("../../../api/control/v1/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("#/components/schemas/"), []byte("#/$defs/"))
	var spec struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	defs := make(map[string]*jsonschema.Schema, len(spec.Components.Schemas))
	for name, raw := range spec.Components.Schemas {
		var definition jsonschema.Schema
		if err := json.Unmarshal(raw, &definition); err != nil {
			t.Fatalf("decode OpenAPI schema %s: %v", name, err)
		}
		defs[name] = &definition
	}
	root := &jsonschema.Schema{
		Schema: "https://json-schema.org/draft/2020-12/schema",
		Ref:    "#/$defs/" + schemaName,
		Defs:   defs,
	}
	resolved, err := root.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve OpenAPI schema %s: %v", schemaName, err)
	}
	return resolved
}
