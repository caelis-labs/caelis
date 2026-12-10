package tuiapp

import (
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/projection"
)

func TestPublishedReplyRendersOnceBeforeContinuation(t *testing.T) {
	ref := session.SessionRef{SessionID: "session"}
	project := func(seq uint64, id string, role model.Role, text string, intermediate bool) eventstream.Envelope {
		message := model.NewTextMessage(role, text)
		event := &session.Event{ID: id, Seq: seq, Type: session.EventTypeOf(&session.Event{Message: &message}), Visibility: session.VisibilityCanonical, MessageID: id, Message: &message, IntermediateReply: intermediate}
		base := projection.EnvelopeBaseFromSessionEvent(ref, event, projection.SessionEventTransport{TurnID: "turn"})
		return projection.ProjectSessionEventEnvelope(base, event)[0]
	}
	before := project(2, "message-a", model.RoleAssistant, "body seen before steering", true)
	after := project(4, "message-b", model.RoleAssistant, "answer after steering", false)
	steer := project(3, "message-user", model.RoleUser, "steering input arrived", false)
	if before.Final || eventstream.SessionResultSequence(before) != 0 || eventstream.SessionResultSequence(after) != 4 {
		t.Fatalf("incorrect result boundaries: intermediate=%+v final=%+v", before, after)
	}
	for _, live := range []bool{true, false} {
		m := newACPEventstreamRegressionModel(t, 100, 36)
		m.currentSessionID = ref.SessionID
		m.beginLiveTurn(SubmissionModeDefault, false, time.Unix(500, 0))
		if live {
			delta := eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: ref.SessionID, TurnID: "turn", Scope: eventstream.ScopeMain,
				Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, MessageID: "message-a", Content: eventstream.TextContent{Type: "text", Text: "body seen before steering"}}}
			m = applyACPEventstreamRegressionEnvelope(t, m, delta)
			for _, env := range []eventstream.Envelope{before, steer, after} {
				m = applyACPEventstreamRegressionEnvelope(t, m, env)
			}
		} else {
			m.beginSessionHistory(sessionViewStartMsg{state: appserver.SessionState{SessionID: ref.SessionID}, replacement: true})
			builder := m.sessionHistory.model
			builder.handleTranscriptEventsMsg(TranscriptEventsMsg{Events: projectResumeReplayEvents([]eventstream.Envelope{before, steer, after}), ReconnectReplay: true})
			m.commitSessionHistory()
		}
		m.flushPendingViewportSync()
		frame := m.View().Content
		first, input, last := strings.Index(frame, "body seen before steering"), strings.Index(frame, "steering input arrived"), strings.Index(frame, "answer after steering")
		if strings.Count(frame, "body seen before steering") != 1 || strings.Count(frame, "answer after steering") != 1 || first >= input || input >= last {
			t.Fatalf("live=%v: %s", live, frame)
		}
	}
}
