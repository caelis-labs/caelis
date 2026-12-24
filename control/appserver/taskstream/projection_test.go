package taskstream

import (
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/internal/eventmeta"
	controltaskstream "github.com/caelis-labs/caelis/control/taskstream"
)

func TestProjectTaskFrameDoesNotProjectChildPermissionOutsideControl(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		TurnID:    "turn-1",
		SessionID: "root-session",
		CallID:    "spawn-call-1",
		ToolName:  "StartThread",
		TaskID:    "task-1",
		Scope:     eventstream.ScopeMain,
	}
	frame := controltaskstream.Frame{
		TerminalID: "child-terminal-1",
		Running:    true,
		State:      "waiting_approval",
		UpdatedAt:  time.Unix(200, 0),
		Event: &session.Event{
			ID:         "approval-child-1",
			Type:       session.EventTypeLifecycle,
			Visibility: session.VisibilityUIOnly,
			Scope: &session.EventScope{
				Participant: session.ParticipantRef{
					ID:           "helper-1",
					Kind:         session.ParticipantKindSubagent,
					Role:         session.ParticipantRoleDelegated,
					DelegationID: "task-1",
				},
				ACP: session.ACPRef{SessionID: "child-session"},
			},
			Protocol: &session.EventProtocol{
				Method: session.ProtocolMethodRequestPermission,
				Permission: &session.ProtocolApproval{
					ToolCall: session.ProtocolToolCall{
						ID:        "shared-call",
						Name:      "Write",
						Kind:      "edit",
						Title:     "Write file",
						Status:    "pending",
						RawInput:  map[string]any{"path": "child.txt"},
						RawOutput: map[string]any{"preview": "new text"},
						Content: []session.ProtocolToolCallContent{{
							Type:    "content",
							Content: session.ProtocolTextContent("child permission detail"),
						}},
					},
					Options: []session.ProtocolApprovalOption{{
						ID: "allow_once", Name: "Allow once", Kind: "allow_once",
					}},
				},
			},
		},
	}

	events := projectTaskStreamFrame(req, frame)
	if len(events) != 0 {
		t.Fatalf("projectTaskStreamFrame() = %#v, want child permission withheld for Control routing", events)
	}
}

func TestProjectTaskFrameBuildsStandardToolUpdateEnvelope(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		TurnID:            "turn-1",
		SessionID:         "session-1",
		CallID:            "call-1",
		ToolName:          "RunCommand",
		TaskHandle:        "command",
		TaskID:            "task-1",
		DisplayTerminalID: "call-1",
		Scope:             eventstream.ScopeMain,
	}

	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: "internal-terminal-1",
		Text:       "ok\n",
		Running:    true,
		UpdatedAt:  time.Unix(100, 0),
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events: %#v", len(events), events)
	}
	env := events[0]
	if env.Kind != eventstream.KindSessionUpdate || env.SessionID != "session-1" {
		t.Fatalf("env = %#v, want session/update for session-1", env)
	}
	update, ok := env.Update.(eventstream.ToolCallUpdate)
	if !ok {
		t.Fatalf("env.Update = %#v, want ToolCallUpdate", env.Update)
	}
	if update.ToolCallID != "call-1" {
		t.Fatalf("tool update = %#v, want call-1", update)
	}
	if update.Name == nil || *update.Name != req.ToolName {
		t.Fatalf("tool name = %v, want %q", update.Name, req.ToolName)
	}
	if update.Kind != nil || update.Title != nil || update.RawInput != nil {
		t.Fatalf("tool update = %#v, stream append should not repeat stable tool fields", update)
	}
	if got := stringPtrValue(update.Status); got != eventstream.ToolStatusInProgress {
		t.Fatalf("status = %q, want in_progress for terminal append", got)
	}
	assertSparseTerminalUpdate(t, update, "call-1")
	if got := toolTerminalOutputText(t, update); got != "ok\n" {
		t.Fatalf("terminal output = %q, want ok output", got)
	}
	if hasLegacyTransientMetadata(update.Meta) {
		t.Fatalf("update.Meta = %#v, want typed delivery without legacy transient shadow", update.Meta)
	}
	streamMeta := eventmeta.RuntimeSection(update.Meta, eventmeta.RuntimeStream)
	if len(streamMeta) != 1 || streamMeta[eventmeta.RuntimeStreamMode] != "append" {
		t.Fatalf("stream meta = %#v, want append mode without Surface reconciliation state", streamMeta)
	}
	toolMeta := eventmeta.RuntimeSection(update.Meta, eventmeta.RuntimeTool)
	if toolMeta["target_handle"] != "command" {
		t.Fatalf("tool meta = %#v, want public Task handle", toolMeta)
	}
	if _, leaked := toolMeta["target_id"]; leaked {
		t.Fatalf("tool meta = %#v, opaque TaskID leaked as display identity", toolMeta)
	}
	assertStreamDelivery(t, env, true)
}

func TestProjectTaskFrameKeepsOneEnvelopeWhenNarrativeCarriesUsage(t *testing.T) {
	t.Parallel()

	req := spawnProjectionRequestForTest()
	event := childMessageEventForStreamTest("child answer")
	event.Meta = map[string]any{"usage": map[string]any{
		"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5,
	}}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Running:    true,
		Event:      event,
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d envelopes, want one cursor-resumable unit: %#v", len(events), events)
	}
	if eventstream.UpdateType(events[0].Update) == eventstream.UpdateUsage {
		t.Fatalf("Task frame projected only sibling usage and lost its narrative: %#v", events[0])
	}
}

func TestProjectTaskFramePreservesClosedCommandExitCode(t *testing.T) {
	t.Parallel()

	exitCode := 7
	req := taskFrameProjectionRequest{
		SessionID:         "session-1",
		CallID:            "call-1",
		ToolName:          "RunCommand",
		TaskID:            "task-1",
		TurnID:            "term-1",
		DisplayTerminalID: "call-1",
		Scope:             eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Closed:     true,
		State:      "failed",
		ExitCode:   &exitCode,
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events: %#v", len(events), events)
	}
	update := requireToolUpdate(t, events[0])
	if got := stringPtrValue(update.Status); got != eventstream.ToolStatusFailed {
		t.Fatalf("final status = %q, want failed", got)
	}
	exit, ok := eventmeta.TerminalExit(update.Meta)
	if !ok || exit.TerminalID != "call-1" || exit.ExitCode == nil || *exit.ExitCode != exitCode {
		t.Fatalf("terminal exit = %#v, %v; want exit code %d", exit, ok, exitCode)
	}
	assertSparseTerminalUpdate(t, update, "call-1")
	streamMeta := eventmeta.RuntimeSection(update.Meta, eventmeta.RuntimeStream)
	if len(streamMeta) != 1 || streamMeta[eventmeta.RuntimeStreamMode] != "final" {
		t.Fatalf("final stream meta = %#v, want final mode without Surface reconciliation state", streamMeta)
	}
}

func TestProjectTaskFramePreservesSplitNewlineFrame(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID: "session-1",
		CallID:    "call-1",
		ToolName:  "RunCommand",
		TaskID:    "task-1",
		TurnID:    "terminal-1",
		Scope:     eventstream.ScopeMain,
	}
	var projected strings.Builder
	for _, frame := range []controltaskstream.Frame{
		{TerminalID: req.TurnID, Text: "Step 1/2", Running: true},
		{TerminalID: req.TurnID, Text: "\n", Running: true},
		{TerminalID: req.TurnID, Text: "Step 2/2\n", Running: true},
	} {
		events := projectTaskStreamFrame(req, frame)
		if len(events) != 1 {
			t.Fatalf("projectTaskStreamFrame(%q) returned %d events: %#v", frame.Text, len(events), events)
		}
		update, ok := events[0].Update.(eventstream.ToolCallUpdate)
		if !ok {
			t.Fatalf("Update = %T, want ToolCallUpdate", events[0].Update)
		}
		projected.WriteString(toolTerminalOutputText(t, update))
	}
	if got, want := projected.String(), "Step 1/2\nStep 2/2\n"; got != want {
		t.Fatalf("projected terminal output = %q, want %q", got, want)
	}
}

func TestProjectTaskFrameFinalDoesNotRepeatStreamedOutput(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID: "root-session",
		CallID:    "command-1",
		ToolName:  "RunCommand",
		TaskID:    "task-1",
		TurnID:    "terminal-1",
		Scope:     eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Text:       "ok\n",
		Closed:     true,
		Running:    false,
		State:      "completed",
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame(RUN_COMMAND closed) returned %d events: %#v", len(events), events)
	}
	update := requireToolUpdate(t, events[0])
	if got := stringPtrValue(update.Status); got != eventstream.ToolStatusCompleted {
		t.Fatalf("status = %q, want completed", got)
	}
	assertSparseTerminalUpdate(t, update, "command-1")
}

func TestProjectTaskFrameProjectsDelegatedTaskSemanticsWithoutParentText(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID:         "root-session",
		CallID:            "task-call-1",
		ToolName:          "Task",
		TaskID:            "jack",
		TurnID:            "subagent-jack",
		DisplayTerminalID: "task-call-1",
		Scope:             eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Text:       "child output\n",
		Running:    true,
		UpdatedAt:  time.Unix(150, 0),
		Event: &session.Event{
			ID:         "child-event-1",
			Type:       session.EventTypeAssistant,
			Visibility: session.VisibilityCanonical,
			Text:       "child output\n",
			Scope: &session.EventScope{
				Participant: session.ParticipantRef{
					ID:           "agent-1",
					Kind:         session.ParticipantKindSubagent,
					Role:         session.ParticipantRoleDelegated,
					DelegationID: "jack",
				},
				ACP: session.ACPRef{SessionID: "child-session"},
			},
		},
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events: %#v, want one embedded child event", len(events), events)
	}
	embedded := events[0]
	if embedded.Scope != eventstream.ScopeSubagent || embedded.ScopeID != "jack" || eventstream.UpdateType(embedded.Update) != eventstream.UpdateAgentMessage {
		t.Fatalf("embedded event = %#v, want subagent agent message", embedded)
	}
	if embedded.ParentTool == nil || embedded.ParentTool.ToolCallID != "task-call-1" || embedded.ParentTool.ToolName != "Task" {
		t.Fatalf("embedded parent relation = %#v, want TASK/task-call-1", embedded.ParentTool)
	}
	assertStreamDelivery(t, embedded, true)
	assertNoLegacyRelationDeliveryMetadata(t, embedded)
	if _, ok := streamEnvelopeTerminalOutput(embedded); ok {
		t.Fatalf("child semantic envelope = %#v, must not carry parent terminal text", embedded)
	}
}

func TestProjectTaskFrameKeepsNoOutputPlaceholderOutOfTerminalBytes(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID: "root-session",
		CallID:    "command-1",
		ToolName:  "RunCommand",
		TaskID:    "task-1",
		TurnID:    "terminal-1",
		Scope:     eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Closed:     true,
		Running:    false,
		State:      "failed",
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame(RUN_COMMAND closed) returned %d events: %#v", len(events), events)
	}
	update := requireToolUpdate(t, events[0])
	if stringPtrValue(update.Status) != eventstream.ToolStatusFailed {
		t.Fatalf("update = %+v, want failed RUN_COMMAND result", update)
	}
	if output, ok := eventmeta.TerminalOutput(update.Meta); ok {
		t.Fatalf("terminal output = %#v, want no synthetic bytes for silent failure", output)
	}
}

func TestProjectTaskFrameProjectsSubagentSemanticEventWithoutParentTerminal(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		TurnID:            "turn-1",
		SessionID:         "root-session",
		CallID:            "spawn-call-1",
		ToolName:          "StartThread",
		TaskID:            "jack",
		DisplayTerminalID: "spawn-call-1",
		Scope:             eventstream.ScopeMain,
	}
	frame := controltaskstream.Frame{
		TerminalID: "subagent-jack-turn-1",
		Text:       "The user wants a file",
		Running:    true,
		UpdatedAt:  time.Unix(200, 0),
		Event: &session.Event{
			ID:         "child-event-1",
			Type:       session.EventTypeAssistant,
			Visibility: session.VisibilityUIOnly,
			Text:       "The user wants a file",
			Scope: &session.EventScope{
				Participant: session.ParticipantRef{
					ID:           "self-1",
					Kind:         session.ParticipantKindSubagent,
					Role:         session.ParticipantRoleDelegated,
					DelegationID: "jack",
				},
				ACP: session.ACPRef{SessionID: "child-session"},
			},
			Protocol: &session.EventProtocol{
				Method: session.ProtocolMethodSessionUpdate,
				Update: &session.ProtocolUpdate{
					SessionUpdate: string(session.ProtocolUpdateTypeAgentMessage),
					MessageID:     "child-message-1",
					Content:       session.ProtocolTextContent("The user wants a file"),
				},
			},
		},
	}

	events := projectTaskStreamFrame(req, frame)
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events, want child semantic event only: %#v", len(events), events)
	}
	assertSpawnSemanticEnvelope(t, events[0], "jack", "spawn-call-1")
	message, ok := events[0].Update.(eventstream.ContentChunk)
	if !ok {
		t.Fatalf("child update = %T, want ContentChunk", events[0].Update)
	}
	content, ok := message.Content.(eventstream.TextContent)
	if !ok || message.SessionUpdate != eventstream.UpdateAgentMessage || message.MessageID != "child-message-1" || content.Text != "The user wants a file" {
		t.Fatalf("child message = %#v, want original ACP message chunk fields", message)
	}
	if _, ok := streamEnvelopeTerminalOutput(events[0]); ok {
		t.Fatalf("child semantic envelope = %#v, want no parent terminal output", events[0])
	}
}

func TestProjectTaskFrameProjectsEventOnlySpawnChildSemantics(t *testing.T) {
	t.Parallel()

	oldText := "old line\n"
	req := spawnProjectionRequestForTest()
	cases := []struct {
		name   string
		event  *session.Event
		assert func(*testing.T, eventstream.Envelope)
	}{
		{
			name: "parent Agent input from recorded controller identity",
			event: &session.Event{
				ID: "child-input-1", Type: session.EventTypeContext, Visibility: session.VisibilityUIOnly,
				Actor: session.ActorRef{Kind: session.ActorKindController, ID: "sdk-kernel", Name: "local"},
				Text:  "continue from parent", Scope: spawnSubagentScope("jack"),
				Protocol: eventProtocolPtrForTest(session.NewAgentCommunicationProtocol(session.ProtocolAgentCommunication{Text: "continue from parent"})),
			},
			assert: func(t *testing.T, env eventstream.Envelope) {
				t.Helper()
				chunk, ok := env.Update.(eventstream.ContentChunk)
				content, contentOK := chunk.Content.(eventstream.TextContent)
				caelisMeta, metaOK := chunk.Meta["caelis"].(map[string]any)
				communicationMeta, communicationOK := caelisMeta[session.AgentCommunicationMetaKey].(map[string]any)
				source, sourceOK := communicationMeta["source"].(map[string]any)
				if env.Kind != eventstream.KindSessionUpdate || !ok || !contentOK ||
					chunk.SessionUpdate != eventstream.UpdateUserMessage || content.Text != "continue from parent" ||
					!metaOK || !communicationOK || !sourceOK ||
					source["kind"] != string(session.ActorKindController) || source["id"] != "parent" || env.Actor != "parent" ||
					env.AgentCommunication != nil || env.AgentCommunicationSource == nil ||
					env.AgentCommunicationSource.ID != "parent" || env.AgentCommunicationSource.Kind != "controller" {
					t.Fatalf("child input = %#v, want standard scoped parent Agent communication", env)
				}
			},
		},
		{
			name: "agent message",
			event: &session.Event{
				ID:         "child-message-1",
				Type:       session.EventTypeAssistant,
				Visibility: session.VisibilityUIOnly,
				Text:       "child answer",
				Scope:      spawnSubagentScope("jack"),
				Protocol: &session.EventProtocol{
					Method: session.ProtocolMethodSessionUpdate,
					Update: &session.ProtocolUpdate{
						SessionUpdate: string(session.ProtocolUpdateTypeAgentMessage),
						MessageID:     "child-message-1",
						Content:       session.ProtocolTextContent("child answer"),
					},
				},
			},
			assert: func(t *testing.T, env eventstream.Envelope) {
				t.Helper()
				update, ok := env.Update.(eventstream.ContentChunk)
				if !ok {
					t.Fatalf("child update = %T, want ContentChunk", env.Update)
				}
				content, ok := update.Content.(eventstream.TextContent)
				if !ok || update.SessionUpdate != eventstream.UpdateAgentMessage || update.MessageID != "child-message-1" || content.Text != "child answer" {
					t.Fatalf("child message update = %#v, want original message fields", update)
				}
			},
		},
		{
			name: "tool update with diff",
			event: &session.Event{
				ID:         "child-tool-update-1",
				Type:       session.EventTypeToolResult,
				Visibility: session.VisibilityUIOnly,
				Scope:      spawnSubagentScope("jack"),
				Protocol: &session.EventProtocol{
					Method: session.ProtocolMethodSessionUpdate,
					Update: &session.ProtocolUpdate{
						SessionUpdate: string(session.ProtocolUpdateTypeToolUpdate),
						ToolCallID:    "child-patch-1",
						Kind:          "Patch",
						Status:        eventstream.ToolStatusCompleted,
						Content: []session.ProtocolToolCallContent{{
							Type:    "diff",
							Path:    "/workspace/demo.txt",
							OldText: &oldText,
							NewText: "new line\n",
						}},
					},
				},
			},
			assert: func(t *testing.T, env eventstream.Envelope) {
				t.Helper()
				update := requireToolUpdate(t, env)
				if update.ToolCallID != "child-patch-1" || update.ToolCallID == "spawn-call-1" {
					t.Fatalf("child tool update = %#v, want distinct child tool call id", update)
				}
				if len(update.Content) != 1 {
					t.Fatalf("child tool content = %#v, want one diff", update.Content)
				}
				diff := update.Content[0]
				if diff.Type != "diff" || diff.Path != "/workspace/demo.txt" || diff.OldText == nil || *diff.OldText != oldText || diff.NewText != "new line\n" {
					t.Fatalf("child tool diff = %#v, want original standard diff fields", diff)
				}
			},
		},
		{
			name: "plan",
			event: &session.Event{
				ID:         "child-plan-1",
				Type:       session.EventTypePlan,
				Visibility: session.VisibilityUIOnly,
				Scope:      spawnSubagentScope("jack"),
				Protocol: &session.EventProtocol{
					Method: session.ProtocolMethodSessionUpdate,
					Update: &session.ProtocolUpdate{
						SessionUpdate: string(session.ProtocolUpdateTypePlan),
						Entries: []session.ProtocolPlanEntry{{
							Content:  "inspect stream projection",
							Status:   "in_progress",
							Priority: "high",
						}},
					},
				},
			},
			assert: func(t *testing.T, env eventstream.Envelope) {
				t.Helper()
				update, ok := env.Update.(eventstream.PlanUpdate)
				if !ok {
					t.Fatalf("child update = %T, want PlanUpdate", env.Update)
				}
				if len(update.Entries) != 1 || update.Entries[0].Content != "inspect stream projection" || update.Entries[0].Status != "in_progress" || update.Entries[0].Priority != "high" {
					t.Fatalf("child plan = %#v, want original plan entry", update)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			actor := tc.event.Actor
			events := projectTaskStreamFrame(req, controltaskstream.Frame{
				TerminalID: req.TurnID,
				Running:    true,
				Event:      tc.event,
			})
			if len(events) != 1 {
				t.Fatalf("projectTaskStreamFrame() returned %d events, want one child semantic event: %#v", len(events), events)
			}
			assertSpawnSemanticEnvelope(t, events[0], "jack", "spawn-call-1")
			tc.assert(t, events[0])
			if tc.event.Actor != actor {
				t.Fatal("Task projection mutated the recorded actor")
			}
		})
	}
}

func eventProtocolPtrForTest(protocol session.EventProtocol) *session.EventProtocol {
	return &protocol
}

func TestProjectTaskFrameDropsDelegatedTextOnlyRunningFrame(t *testing.T) {
	t.Parallel()

	req := spawnProjectionRequestForTest()
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Text:       "child stream text\n",
		Running:    true,
	})
	if len(events) != 0 {
		t.Fatalf("projectTaskStreamFrame(text-only) = %#v, want no compatibility output", events)
	}

	events = projectTaskStreamFrame(req, controltaskstream.Frame{TerminalID: req.TurnID, Running: true})
	if len(events) != 0 {
		t.Fatalf("projectTaskStreamFrame(empty) = %#v, want no output", events)
	}
}

func TestProjectTaskFrameMarksClosedSpawnEventFinalWithoutParentCopy(t *testing.T) {
	t.Parallel()

	req := spawnProjectionRequestForTest()
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Closed:     true,
		State:      "completed",
		Event: &session.Event{
			ID:         "child-message-final",
			Type:       session.EventTypeAssistant,
			Visibility: session.VisibilityUIOnly,
			Text:       "child final semantic result",
			Scope:      spawnSubagentScope("jack"),
			Protocol: &session.EventProtocol{
				Method: session.ProtocolMethodSessionUpdate,
				Update: &session.ProtocolUpdate{
					SessionUpdate: string(session.ProtocolUpdateTypeAgentMessage),
					MessageID:     "child-message-final",
					Content:       session.ProtocolTextContent("child final semantic result"),
				},
			},
		},
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events, want only the child semantic event: %#v", len(events), events)
	}
	assertSpawnSemanticEnvelope(t, events[0], "jack", "spawn-call-1")
	if !events[0].Final {
		t.Fatalf("closed child semantic envelope = %#v, want final Task-stream frame", events[0])
	}
	if update, ok := events[0].Update.(eventstream.ContentChunk); !ok || update.MessageID != "child-message-final" {
		t.Fatalf("closed child semantic update = %#v, want final child message", events[0].Update)
	}
}

func TestProjectTaskFrameSubagentFinalStatesAreLifecycleOnly(t *testing.T) {
	t.Parallel()

	cases := []string{"completed", "failed", "cancelled", "interrupted", "terminated", "unknown_outcome"}
	for _, tc := range cases {
		tc := tc
		t.Run(tc, func(t *testing.T) {
			req := spawnProjectionRequestForTest()
			events := projectTaskStreamFrame(req, controltaskstream.Frame{
				TerminalID: req.TurnID,
				Text:       "### accumulated child output\n",
				Closed:     true,
				State:      tc,
			})
			if len(events) != 1 {
				t.Fatalf("projectTaskStreamFrame(%s) returned %d events, want one Task lifecycle: %#v", tc, len(events), events)
			}
			if events[0].Kind != eventstream.KindLifecycle || events[0].Lifecycle == nil || events[0].Lifecycle.State != tc || !events[0].Final {
				t.Fatalf("Task terminal = %#v, want final lifecycle %q", events[0], tc)
			}
			if events[0].Update != nil {
				t.Fatalf("Task terminal update = %#v, must not manufacture a parent tool result", events[0].Update)
			}
			if events[0].ParentTool == nil || events[0].ParentTool.ToolCallID != "spawn-call-1" {
				t.Fatalf("Task terminal parent = %#v, want canonical Spawn relation", events[0].ParentTool)
			}
		})
	}
}

func TestProjectTaskFrameDoesNotPromoteDelegatedResultIntoParentTool(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID:         "root-session",
		CallID:            "spawn-call-1",
		ToolName:          "StartThread",
		TaskID:            "jack",
		TurnID:            "subagent-jack",
		DisplayTerminalID: "spawn-call-1",
		Scope:             eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: "subagent-jack-turn-1",
		Text:       "Final child result\n",
		Closed:     true,
		Running:    false,
		State:      "completed",
	})
	if len(events) != 1 {
		t.Fatalf("projectTaskStreamFrame() returned %d events, want Task lifecycle: %#v", len(events), events)
	}
	if events[0].Kind != eventstream.KindLifecycle || events[0].Lifecycle == nil || events[0].Lifecycle.State != eventstream.LifecycleStateCompleted || events[0].Update != nil {
		t.Fatalf("Task terminal = %#v, want lifecycle-only completion", events[0])
	}
}

func TestProjectTaskFrameSuppressesEmbeddedParentToolEcho(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{
		SessionID: "root-session",
		CallID:    "spawn-call-1",
		ToolName:  "StartThread",
		TaskID:    "jack",
		Scope:     eventstream.ScopeMain,
	}
	events := projectTaskStreamFrame(req, controltaskstream.Frame{
		TerminalID: req.TurnID,
		Running:    true,
		Event: &session.Event{
			Type:       session.EventTypeToolCall,
			Visibility: session.VisibilityCanonical,
			Scope: &session.EventScope{
				Participant: session.ParticipantRef{
					ID:           "self-1",
					Kind:         session.ParticipantKindSubagent,
					Role:         session.ParticipantRoleDelegated,
					DelegationID: "jack",
				},
				ACP: session.ACPRef{SessionID: "child-session"},
			},
			Protocol: &session.EventProtocol{
				Method: session.ProtocolMethodSessionUpdate,
				Update: &session.ProtocolUpdate{
					SessionUpdate: string(session.ProtocolUpdateTypeToolCall),
					ToolCallID:    "spawn-call-1",
					Kind:          "StartThread",
					Title:         `SPAWN {"agent":"self","prompt":"inspect"}`,
					Status:        "running",
					RawInput:      map[string]any{"agent": "self", "prompt": "inspect"},
				},
			},
		},
	})
	if len(events) != 0 {
		t.Fatalf("projectTaskStreamFrame() = %#v, want parent SPAWN tool echo suppressed", events)
	}
}

type streamFrameEnvelopeExpectation struct {
	parentCallID      string
	parentTool        string
	transient         bool
	terminalOutput    string
	hasTerminalOutput bool
}

func assertStreamFrameEnvelopeExpectation(t *testing.T, env eventstream.Envelope, want streamFrameEnvelopeExpectation) {
	t.Helper()
	if want.parentCallID == "" {
		if env.ParentTool != nil {
			t.Fatalf("parent relation = %#v, want none", env.ParentTool)
		}
	} else if env.ParentTool == nil || env.ParentTool.ToolCallID != want.parentCallID || env.ParentTool.ToolName != want.parentTool {
		t.Fatalf("parent relation = %#v, want %s/%s", env.ParentTool, want.parentTool, want.parentCallID)
	}
	assertStreamDelivery(t, env, want.transient)
	gotTerminalOutput, hasTerminalOutput := streamEnvelopeTerminalOutput(env)
	if hasTerminalOutput != want.hasTerminalOutput || gotTerminalOutput != want.terminalOutput {
		t.Fatalf("terminal output = %q/%t, want %q/%t; env=%#v", gotTerminalOutput, hasTerminalOutput, want.terminalOutput, want.hasTerminalOutput, env)
	}
}

func streamEnvelopeTerminalOutput(env eventstream.Envelope) (string, bool) {
	if env.Kind != eventstream.KindSessionUpdate {
		return "", false
	}
	update, ok := eventstream.CloneUpdate(env.Update).(eventstream.ToolCallUpdate)
	if !ok {
		return "", false
	}
	output, ok := eventmeta.TerminalOutput(update.Meta)
	if !ok {
		return "", false
	}
	return output.Data, true
}

func childMessageEventForStreamTest(text string) *session.Event {
	return &session.Event{
		ID:         "child-message-stream-1",
		Type:       session.EventTypeAssistant,
		Visibility: session.VisibilityUIOnly,
		Text:       text,
		Scope:      spawnSubagentScope("jack"),
		Protocol: &session.EventProtocol{
			Method: session.ProtocolMethodSessionUpdate,
			Update: &session.ProtocolUpdate{
				SessionUpdate: string(session.ProtocolUpdateTypeAgentMessage),
				MessageID:     "child-message-stream-1",
				Content:       session.ProtocolTextContent(text),
			},
		},
	}
}

func spawnProjectionRequestForTest() taskFrameProjectionRequest {
	return taskFrameProjectionRequest{
		TurnID:            "turn-1",
		SessionID:         "root-session",
		CallID:            "spawn-call-1",
		ToolName:          "StartThread",
		TaskID:            "jack",
		DisplayTerminalID: "spawn-call-1",
		Scope:             eventstream.ScopeMain,
	}
}

func spawnSubagentScope(taskID string) *session.EventScope {
	return &session.EventScope{
		Participant: session.ParticipantRef{
			ID:           "self-1",
			Kind:         session.ParticipantKindSubagent,
			Role:         session.ParticipantRoleDelegated,
			DelegationID: taskID,
		},
		ACP: session.ACPRef{SessionID: "child-session"},
	}
}

func assertSpawnSemanticEnvelope(t *testing.T, env eventstream.Envelope, taskID string, parentCallID string) {
	t.Helper()
	if env.Kind != eventstream.KindSessionUpdate || env.Scope != eventstream.ScopeSubagent || env.ScopeID != taskID {
		t.Fatalf("child envelope = %#v, want scoped subagent semantic event for task %q", env, taskID)
	}
	if env.ParentTool == nil || env.ParentTool.ToolCallID != parentCallID || env.ParentTool.ToolName != "StartThread" {
		t.Fatalf("child parent relation = %#v, want SPAWN/%q", env.ParentTool, parentCallID)
	}
	assertStreamDelivery(t, env, true)
	assertNoLegacyRelationDeliveryMetadata(t, env)
}

func assertNoLegacyRelationDeliveryMetadata(t *testing.T, env eventstream.Envelope) {
	t.Helper()
	if parentCallID := eventmeta.String(env.Meta, eventmeta.Root, eventmeta.Runtime, eventmeta.RuntimeStream, eventmeta.RuntimeStreamParentCallID); parentCallID != "" {
		t.Fatalf("envelope meta parent_call_id = %q, want typed-only relation; meta=%#v", parentCallID, env.Meta)
	}
	if parentTool := eventmeta.String(env.Meta, eventmeta.Root, eventmeta.Runtime, eventmeta.RuntimeStream, eventmeta.RuntimeStreamParentTool); parentTool != "" {
		t.Fatalf("envelope meta parent_tool = %q, want typed-only relation; meta=%#v", parentTool, env.Meta)
	}
	if hasLegacyTransientMetadata(env.Meta) {
		t.Fatalf("envelope meta = %#v, want no legacy delivery shadow", env.Meta)
	}
}

func hasLegacyTransientMetadata(meta map[string]any) bool {
	caelis, _ := meta[eventmeta.Root].(map[string]any)
	transient, _ := caelis["transient"].(bool)
	return transient
}

func assertStreamDelivery(t *testing.T, env eventstream.Envelope, transient bool) {
	t.Helper()
	if env.Delivery == nil {
		t.Fatalf("envelope delivery = nil, want transient=%t", transient)
	}
	if (env.Delivery.Mode == eventstream.DeliveryTransient) != transient {
		t.Fatalf("envelope delivery = %#v, want transient=%t", env.Delivery, transient)
	}
}

func requireToolUpdate(t *testing.T, env eventstream.Envelope) eventstream.ToolCallUpdate {
	t.Helper()
	if env.Kind != eventstream.KindSessionUpdate {
		t.Fatalf("env kind = %q, want %q", env.Kind, eventstream.KindSessionUpdate)
	}
	update, ok := eventstream.CloneUpdate(env.Update).(eventstream.ToolCallUpdate)
	if !ok {
		t.Fatalf("env = %#v, want ToolCallUpdate", env)
	}
	return update
}

func toolTerminalOutputText(t *testing.T, update eventstream.ToolCallUpdate) string {
	t.Helper()
	output, ok := eventmeta.TerminalOutput(update.Meta)
	if !ok {
		t.Fatalf("meta = %#v, want terminal_output", update.Meta)
	}
	return output.Data
}

func assertStreamTerminalInfo(t *testing.T, meta map[string]any, terminalID string) {
	t.Helper()
	info, ok := eventmeta.TerminalInfo(meta)
	if !ok || info.TerminalID != terminalID {
		t.Fatalf("terminal_info = %#v, want %q", meta, terminalID)
	}
}

func assertSparseTerminalUpdate(t *testing.T, update eventstream.ToolCallUpdate, terminalID string) {
	t.Helper()
	if update.Content != nil {
		t.Fatalf("content = %#v, want omitted sparse-patch content", update.Content)
	}
	assertStreamTerminalInfo(t, update.Meta, terminalID)
}

func stringPtrValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func TestStreamParentEchoMatchingUsesExactToolName(t *testing.T) {
	t.Parallel()

	req := taskFrameProjectionRequest{CallID: "call-1", ToolName: "StartThread"}
	event := &session.Event{Tool: &session.EventTool{ID: "call-1", Name: "SPAWN"}}
	if streamFrameSessionEventIsParentToolEcho(req, event) {
		t.Fatal("SPAWN alias unexpectedly matched exact Spawn parent")
	}
}

func TestChildTaskFramePreservesDirectScriptParent(t *testing.T) {
	req := spawnProjectionRequestForTest()
	for _, direct := range []bool{false, true} {
		event := &session.Event{Type: session.EventTypeToolCall, Scope: spawnSubagentScope("jack"), Tool: &session.EventTool{ID: "actual-child", Name: "service__lookup", Status: "started"}}
		if direct {
			event.Tool.Parent = &session.EventParentTool{CallID: "actual-script", Name: "js_exec"}
		}
		out := projectTaskStreamFrame(req, controltaskstream.Frame{Event: event, Running: true})
		want := req.CallID
		if direct {
			want = "actual-script"
		}
		if len(out) != 1 || out[0].ParentTool == nil || out[0].ParentTool.ToolCallID != want || out[0].ScopeID != req.TaskID {
			t.Fatalf("direct=%v frame=%+v", direct, out)
		}
	}
}

func TestCodeModeTaskStreamProjectsIndependentScriptCompletion(t *testing.T) {
	for _, kind := range []task.Kind{task.KindCodeMode, task.KindCommand} {
		for _, completion := range []string{"completed", "failed"} {

			events := commandTaskStreamFrameEvents(taskFrameProjectionRequest{TaskKind: kind, CallID: "script", ToolName: "js_exec"}, controltaskstream.Frame{Closed: true, State: "failed", ScriptCompletion: completion})
			update := events[0].Update.(eventstream.ToolCallUpdate)
			value := update.Meta[codemode.MetadataScriptCompletion]
			if kind == task.KindCodeMode && value != completion {
				t.Fatalf("lost original completion %v", update.Meta)
			}
			if kind != task.KindCodeMode && value != nil {
				t.Fatal("inferred completion from arbitrary command output")
			}
			if update.Status == nil || *update.Status != "failed" {
				t.Fatal("changed cumulative state")
			}
		}
	}
}

func TestProjectPreviewReplacesTailAndCarriesExit(t *testing.T) {
	req := taskFrameProjectionRequest{SessionID: "session-1", CallID: "call-1", ToolName: "RunCommand", TaskID: "task-1", DisplayTerminalID: "call-1", Scope: eventstream.ScopeMain}
	code := 17
	for _, closed := range []bool{false, true} {
		frame := controltaskstream.Frame{Preview: true, Text: "tail\n", TerminalID: "term-1", Running: !closed, Closed: closed}
		if closed {
			frame.ExitCode = &code
			frame.State = "failed"
		}
		events := projectTaskStreamFrame(req, frame)
		if len(events) != 1 {
			t.Fatal(events)
		}
		update := requireToolUpdate(t, events[0])
		output, ok := eventmeta.TerminalOutput(update.Meta)
		if !ok || !output.Replacement || output.Data != frame.Text {
			t.Fatal(output)
		}
		exit, ok := eventmeta.TerminalExit(update.Meta)
		if ok != closed || closed && (exit.ExitCode == nil || *exit.ExitCode != code) {
			t.Fatal(exit)
		}
	}
}

func TestProjectChildStopPreservesSafeReason(t *testing.T) {
	frame := controltaskstream.Frame{State: "interrupted", StopReason: "cancelled", Reason: "The external agent stopped.", Closed: true}
	events := projectTaskStreamFrame(spawnProjectionRequestForTest(), frame)
	if len(events) != 1 || events[0].Lifecycle == nil || events[0].Lifecycle.Reason != frame.Reason || events[0].Lifecycle.StopReason != frame.StopReason || events[0].Lifecycle.State != frame.State || eventstream.IsTurnTerminalLifecycle(events[0]) {
		t.Fatalf("child terminal=%+v", events)
	}
}
