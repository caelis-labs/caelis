package runtime

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
)

type steeringReplyStore struct {
	*sessionfile.Store
	fault string
}

func (s *steeringReplyStore) AppendEvents(ctx context.Context, req session.AppendEventsRequest) ([]*session.Event, error) {
	if len(req.Events) == 0 || !req.Events[0].IntermediateReply {
		return s.Store.AppendEvents(ctx, req)
	}
	if s.fault == "before" {
		return nil, errors.New("reply and input write failed")
	}
	persisted, err := s.Store.AppendEvents(ctx, req)
	if err == nil && s.fault == "after" {
		return nil, errors.New("reply and input committed but acknowledgement lost")
	}
	return persisted, err
}

func TestSteeringAfterPublishedReply(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		mode                  hook.StreamMode
		fault                 string
		incomplete, wantReply bool
	}{
		{name: "published", mode: hook.StreamIncrementalRetry, wantReply: true},
		{name: "lost acknowledgement", mode: hook.StreamIncrementalRetry, fault: "after", wantReply: true},
		{name: "failed write", mode: hook.StreamIncremental, fault: "before"},
		{name: "buffered", mode: hook.StreamBuffered},
		{name: "truncated", mode: hook.StreamIncrementalRetry, incomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cfg := sessionfile.Config{RootDir: t.TempDir()}
			store := &steeringReplyStore{Store: newLogicalFileStore(t, cfg), fault: tc.fault}
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "reader"})
			if err != nil {
				t.Fatal(err)
			}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}, Hooks: hook.Set{StreamMode: tc.mode}})
			if err != nil {
				t.Fatal(err)
			}

			firstDelta, finish := make(chan struct{}), make(chan struct{})
			var requests []*model.Request
			llm := &hookStreamModel{observe: func(req *model.Request) { requests = append(requests, model.CloneRequest(req)) },
				emit: func(i int, yield func(*model.StreamEvent, error) bool) {
					body := "subsequent answer"
					response := &model.Response{TurnComplete: true, Status: model.ResponseStatusCompleted, FinishReason: model.FinishReasonStop, FinishReasonReported: true}
					if i == 1 {
						body = "published body"
						if !yield(hookTextDelta("published "), nil) {
							return
						}
						close(firstDelta)
						select {
						case <-finish:
						case <-ctx.Done():
							return
						}
						if tc.incomplete {
							response.FinishReason = model.FinishReasonLength
						}
					}
					response.Message = model.NewTextMessage(model.RoleAssistant, body)
					yield(model.StreamEventFromResponse(response), nil)
				}}
			stream := true
			capture := &testSourceCapture{}
			run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "original request", AgentSpec: agent.AgentSpec{Model: llm, Request: agent.ModelRequestOptions{Stream: &stream}}, SourceObserver: capture})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-firstDelta:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for _, sub := range []agent.Submission{
				{Kind: agent.SubmissionKindAgentCommunication, Inputs: []agent.AgentCommunicationInput{{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "helper"}, Input: "report from helper", MessageID: "helper-report"}}},
				{Kind: agent.SubmissionKindConversation, Text: "new instruction"},
			} {
				if err := run.Handle.Submit(sub); err != nil {
					t.Fatal(err)
				}
			}
			close(finish)
			runErr := run.Handle.WaitCompletion(ctx)
			reopened := newLogicalFileStore(t, cfg)
			loaded, err := reopened.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			var canonical []*session.Event
			for _, event := range loaded.Events {
				if event.Type == session.EventTypeAssistant || event.Type == session.EventTypeUser || session.IsAgentCommunicationProtocol(event) {
					canonical = append(canonical, event)
				}
			}
			if tc.fault == "before" {
				if runErr == nil || len(canonical) != 1 || len(requests) != 1 {
					t.Fatalf("failed admission: err=%v history=%v requests=%d", runErr, canonical, len(requests))
				}
				return
			}
			if runErr != nil {
				t.Fatal(runErr)
			}
			want := []string{"original request", "report from helper\n\nFrom: helper", "new instruction", "subsequent answer"}
			if tc.wantReply {
				want = slices.Insert(want, 1, "published body")
			}
			if len(canonical) != len(want) || len(requests) != 2 {
				t.Fatalf("history=%d requests=%d; want %d and 2", len(canonical), len(requests), len(want))
			}
			for i, event := range canonical {
				if session.EventText(event) != want[i] || event.IntermediateReply != (tc.wantReply && i == 1) || event.Scope.TurnID != canonical[0].Scope.TurnID {
					t.Fatalf("event[%d] = %q intermediate=%v scope=%+v", i, session.EventText(event), event.IntermediateReply, event.Scope)
				}
			}
			if tc.wantReply {
				var published string
				for _, e := range capture.Events() {
					if session.IsUIOnly(e) && session.EventMessageID(e) == canonical[1].MessageID {
						published += session.EventText(e)
					}
				}
				if published != "published body" || canonical[1].MessageID == canonical[len(canonical)-1].MessageID {
					t.Fatalf("published text or identity differs from reopened reply: %q", published)
				}
			}
			// Issue an ordinary request through a fresh Runtime and file Store.
			// Its history through the steering input must match the continuing Run.
			restart, err := New(Config{Sessions: reopened, AgentFactory: chat.Factory{}})
			if err != nil {
				t.Fatal(err)
			}
			probe := &capturingContextModel{messages: make(chan []model.Message, 1)}
			next, err := restart.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "probe", AgentSpec: agent.AgentSpec{Model: probe}})
			if err != nil {
				t.Fatal(err)
			}
			if err := next.Handle.WaitCompletion(ctx); err != nil {
				t.Fatal(err)
			}
			replayed := <-probe.messages
			live := requests[1].Messages
			if len(live) != len(want)-1 || len(replayed) != len(live)+2 || !reflect.DeepEqual(live, replayed[:len(live)]) {
				t.Fatalf("continued and reopened requests differ: live=%v replay=%v", live, replayed)
			}
			if tc.wantReply && (live[1].Role != model.RoleAssistant || live[1].TextContent() != "published body") {
				t.Fatalf("continued request lost the published assistant role or body")
			}
		})
	}
}

func TestAsyncCompactionRetainsPublishedReplyBeforeLateInput(t *testing.T) {
	for _, duringFinalDrain := range []bool{false, true} {
		name := "adopt checkpoint"
		if duringFinalDrain {
			name = "input during final drain"
		}
		t.Run(name, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			h.rt.hooks.StreamMode = hook.StreamIncrementalRetry
			h.llm.ignoreStop = true
			h.llm.cancelObserved = make(chan struct{})
			run := h.run(t)
			inFlight := h.startCandidate(t)
			const body = "blue group has three items"
			if duringFinalDrain {
				h.llm.responses <- asyncTextResponse(body, 500)
				receiveSnapshotValue(t, h.llm.cancelObserved)
			} else {
				h.completeCandidate(t, inFlight.scope)
			}
			mail := agent.Submission{Kind: agent.SubmissionKindAgentCommunication, Actor: session.ActorRef{Kind: session.ActorKindParticipant, ID: "green"}, Text: "green group has four"}
			if err := run.Handle.Submit(mail); err != nil {
				t.Fatal(err)
			}
			if duringFinalDrain {
				h.llm.summaries <- asyncTextResponse(asyncFixtureSummary, 2100)
			} else {
				h.llm.responses <- asyncTextResponse(body, 500)
			}
			continued := receiveSnapshotValue(t, h.llm.foreground).request
			msgs := continued.Messages
			if len(msgs) < 3 || msgs[len(msgs)-2].Role != model.RoleAssistant || msgs[len(msgs)-2].TextContent() != body || msgs[len(msgs)-1].TextContent() != "green group has four\n\nFrom: green" {
				t.Fatalf("continued request lost ordered assistant/mail tail: %v", requestMessageTexts(continued))
			}
			if !duringFinalDrain && !strings.Contains(msgs[0].TextContent(), "CONTEXT CHECKPOINT") {
				t.Fatal("expected to continue from the adopted checkpoint")
			}
			h.llm.responses <- asyncTextResponse("seven items", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
			if h.effects.Load() != 1 {
				t.Fatalf("earlier tool ran %d times", h.effects.Load())
			}
		})
	}
}
