package projection_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/internal/eventmeta"
	"github.com/caelis-labs/caelis/control/appserver/projection"
	"github.com/caelis-labs/caelis/control/appserver/wirev1"
)

func TestProjectEventRejectsLegacyCommandObservationWithMismatchedRange(t *testing.T) {
	t.Parallel()
	meta := eventmeta.WithRuntimeSection(nil, "binding", map[string]any{"task_result": true})
	meta = eventmeta.WithRuntimeSection(meta, eventmeta.RuntimeTask, map[string]any{
		"task_id": "task-1", eventmeta.RuntimeOutputStart: int64(0),
		eventmeta.RuntimeOutputCursor: int64(80 << 10), eventmeta.RuntimeOutputDelta: "old retained suffix\n",
	})
	updates, err := projection.ProjectEvent(&session.Event{
		SessionID: "session-1", Type: session.EventTypeToolResult, Meta: meta,
		Tool: &session.EventTool{
			ID: "call-1", Name: "RunCommand", Status: eventstream.ToolStatusCompleted,
			Output: map[string]any{"result": "grouped model result\n"},
		},
	})
	if err != nil || len(updates) != 1 {
		t.Fatalf("projected %d updates, %v; want one terminal lifecycle update", len(updates), err)
	}
	update, ok := updates[0].(eventstream.ToolCallUpdate)
	if !ok {
		t.Fatalf("projection = %T, want a tool update", updates[0])
	}
	if _, ok := eventmeta.TerminalOutput(update.Meta); ok {
		t.Fatal("projected legacy suffix as exact terminal bytes")
	}
	if eventmeta.RuntimeSection(update.Meta, eventmeta.RuntimeTask)[eventmeta.RuntimeOutputWindowTruncated] != true {
		t.Fatal("projection did not report the lost output range")
	}
}

func TestProjectSessionEventKeepsOversizedCommandObservationExact(t *testing.T) {
	const (
		recoveryCap = 4 << 20
		feedPageCap = appserver.MaxFeedReplacementPageBytes
		start       = int64(13)
	)
	for _, tc := range []struct {
		name     string
		output   string
		protocol bool
	}{
		{name: "native recovery window", output: "é\x00" + strings.Repeat("\x01", recoveryCap-4) + "\n"},
		{name: "protocol metadata", output: strings.Repeat("\x01", 96<<10) + "\n", protocol: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := eventmeta.WithRuntimeSection(nil, "binding", map[string]any{"task_result": true})
			meta = eventmeta.WithRuntimeSection(meta, eventmeta.RuntimeTask, map[string]any{
				"task_id": "task-1", eventmeta.RuntimeOutputStart: start,
				eventmeta.RuntimeOutputCursor: start + int64(len(tc.output)),
				eventmeta.RuntimeOutputDelta:  tc.output, eventmeta.RuntimeOutputWindowTruncated: true,
			})
			event := &session.Event{
				ID: "command-final", Seq: 3, SessionID: "session-1", Type: session.EventTypeToolResult,
				Visibility: session.VisibilityCanonical,
				Meta:       meta,
				Tool: &session.EventTool{
					ID: "call-1", Name: "RunCommand", Status: eventstream.ToolStatusCompleted,
					Output: map[string]any{"result": "grouped model result\n", "exit_code": 0},
				},
			}
			if tc.protocol {
				event.Tool = nil
				name := "RunCommand"
				event.Protocol = &session.EventProtocol{Method: session.ProtocolMethodSessionUpdate, Update: &session.ProtocolUpdate{
					SessionUpdate: eventstream.UpdateToolCallInfo, ToolCallID: "call-1", Name: &name,
					Status: eventstream.ToolStatusCompleted, Meta: eventmeta.WithTerminalOutput(meta, "call-1", tc.output),
				}}
			}
			base := projection.EnvelopeBaseFromSessionEvent(session.SessionRef{SessionID: "session-1"}, event, projection.SessionEventTransport{})
			envelopes := projection.ProjectSessionEventEnvelope(base, event)
			if len(envelopes) != 1 {
				t.Fatalf("projection returned %d envelopes, want one terminal update", len(envelopes))
			}
			envelope := envelopes[0]
			update, ok := envelope.Update.(eventstream.ToolCallUpdate)
			if !ok {
				t.Fatalf("projection = %T, want a tool update", envelope.Update)
			}
			output, ok := eventmeta.TerminalOutput(update.Meta)
			if !ok || output.TerminalID != "call-1" || output.Data != tc.output || output.Replacement {
				t.Fatalf("projected terminal = ID %q, %d bytes, replacement %v; want exact %d-byte delta", output.TerminalID, len(output.Data), output.Replacement, len(tc.output))
			}
			taskMeta := eventmeta.RuntimeSection(update.Meta, eventmeta.RuntimeTask)
			if taskMeta[eventmeta.RuntimeOutputStart] != start || taskMeta[eventmeta.RuntimeOutputCursor] != start+int64(len(tc.output)) || taskMeta[eventmeta.RuntimeOutputWindowTruncated] != true {
				t.Fatal("projection lost the exact observation range or prefix gap")
			}
			if taskMeta[eventmeta.RuntimeOutputDelta] != nil || eventmeta.RuntimeSection(envelope.Meta, eventmeta.RuntimeTask)[eventmeta.RuntimeOutputDelta] != nil {
				t.Fatal("projection duplicated terminal bytes in runtime metadata")
			}
			if _, ok := eventmeta.TerminalOutput(envelope.Meta); ok {
				t.Fatal("projection duplicated terminal bytes in envelope metadata")
			}
			spooled, err := json.Marshal(envelope)
			if err != nil || len(spooled) > feedPageCap {
				t.Fatalf("spool envelope = %d bytes, %v; limit is %d", len(spooled), err, feedPageCap)
			}
			wire, err := wirev1.MarshalEnvelope(envelope)
			if err != nil || len(wire) > feedPageCap {
				t.Fatalf("wire envelope = %d bytes, %v; limit is %d", len(wire), err, feedPageCap)
			}
			t.Logf("%d terminal bytes encode to %d spool bytes and %d wire bytes", len(tc.output), len(spooled), len(wire))
			decoded, err := wirev1.UnmarshalEnvelope(wire)
			if err != nil {
				t.Fatalf("decode wire envelope: %v", err)
			}
			decodedUpdate, ok := decoded.Update.(eventstream.ToolCallUpdate)
			if !ok {
				t.Fatalf("decoded projection = %T, want a tool update", decoded.Update)
			}
			if got, ok := eventmeta.TerminalOutput(decodedUpdate.Meta); !ok || got != output {
				t.Fatalf("wire round trip changed terminal observation, got %d bytes", len(got.Data))
			}
		})
	}
}
