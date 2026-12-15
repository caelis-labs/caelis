package runtime

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

type steerGenerationModel struct {
	remote   bool
	serial   bool
	generate func(context.Context, *model.Request, func(*model.StreamEvent, error) bool)
}

func (*steerGenerationModel) Name() string { return "steer-generation" }
func (m *steerGenerationModel) Capabilities() model.Capabilities {
	caps := runtimeTestModelCapabilities()
	caps.ParallelToolCalls = !m.serial
	return caps
}
func (m *steerGenerationModel) UsesProviderExecutedTools(*model.Request) bool { return m.remote }
func (m *steerGenerationModel) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) { m.generate(ctx, req, yield) }
}

func steerBatch() *model.StreamEvent {
	return model.StreamEventFromResponse(&model.Response{Message: model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{ID: "one", Name: "shared", Args: "{}"}, {ID: "two", Name: "shared", Args: "{}"}}, ""), TurnComplete: true})
}

func TestSteerToolBatchRelease(t *testing.T) {
	for _, stage := range []string{"generating", "receipt", "parallel", "serial"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sessions, active := newTestSessionService(t, "steer-"+stage)
			rt, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{SystemPrompt: "fixed"}})
			if err != nil {
				t.Fatal(err)
			}
			reached, proceed := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(proceed) })
			defer release()
			pause := sync.OnceFunc(func() { close(reached); <-proceed })
			var effects atomic.Int32
			var requests []*model.Request
			llm := &steerGenerationModel{serial: stage == "serial", generate: func(_ context.Context, req *model.Request, yield func(*model.StreamEvent, error) bool) {
				requests = append(requests, model.CloneRequest(req))
				if len(requests) == 1 {
					if stage == "generating" {
						pause()
					}
					yield(steerBatch(), nil)
					return
				}
				yield(model.StreamEventFromResponse(textResponse("done", model.Usage{})), nil)
			}}
			target := tool.NamedTool{Def: snapshotTestTool("fixed", nil).Definition(), Invoke: func(ctx context.Context, call tool.Call) (tool.Result, error) {
				n := effects.Add(1)
				if stage == "parallel" {
					if n == 2 {
						close(reached)
					}
					<-proceed
				}
				if stage == "serial" {
					pause()
				}
				return tool.Result{Content: []tool.ContentBlock{tool.Text("result " + call.ID)}}, ctx.Err()
			}}
			capture := &testSourceCapture{}
			observer := agent.SourceEventObserverFunc(func(ctx context.Context, event agent.SourceEvent) error {
				if stage == "receipt" && session.IsModelInvocationReceipt(event.Canonical) {
					pause()
				}
				return capture.ObserveSourceEvent(ctx, event)
			})
			run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "original", AgentSpec: agent.AgentSpec{Model: llm, Tools: []tool.Tool{target}}, SourceObserver: observer})
			if err != nil {
				t.Fatal(err)
			}
			receiveSnapshotValue(t, reached)
			if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: "change direction", Metadata: map[string]any{"steering_operation_id": "edit"}}); err != nil {
				t.Fatal(err)
			}
			release()
			if err := run.Handle.WaitCompletion(ctx); err != nil {
				t.Fatal(err)
			}
			var calls, results, inputs []string
			for _, e := range capture.Events() {
				switch e.Type {
				case session.EventTypeToolCall:
					calls = append(calls, e.Tool.ID)
				case session.EventTypeToolResult:
					results = append(results, e.Tool.ID)
				case session.EventTypeUser:
					if e.Meta["steering_operation_id"] == "edit" {
						inputs = append(inputs, session.EventText(e))
						if len(calls) != len(results) {
							t.Fatal("steering split batch")
						}
					}
				}
			}
			var want []string
			if stage == "parallel" || stage == "serial" {
				want = []string{"one", "two"}
			}
			t.Logf("calls=%q results=%q effects=%d edits=%q requests=%d", calls, results, effects.Load(), inputs, len(requests))
			if !slices.Equal(calls, want) || !slices.Equal(results, want) || int(effects.Load()) != len(want) || !slices.Equal(inputs, []string{"change direction"}) || len(requests) != 2 {
				t.Fatal("unexpected dispatch or admission")
			}
			first, next := requests[0], requests[1]
			if len(next.Messages) < 2 || !reflect.DeepEqual(first.Tools, next.Tools) || !reflect.DeepEqual(first.Instructions, next.Instructions) || !reflect.DeepEqual(first.Messages, next.Messages[:1]) || next.Messages[len(next.Messages)-1].TextContent() != "change direction" {
				t.Fatal("request prefix or steering changed")
			}
			if len(want) == 0 && len(next.Messages) != 2 {
				t.Fatal("discarded batch reached provider")
			}
			if len(want) > 0 && (len(next.Messages) != 5 || next.Messages[1].ToolCallCount() != 2 || next.Messages[2].ToolResultCount() != 1 || next.Messages[3].ToolResultCount() != 1) {
				t.Fatal("tool results missing")
			}
		})
	}
}

func TestSteerOnlyCancelsGeneration(t *testing.T) {
	for _, mode := range []string{"continue", "stop", "provider effect", "provider failure", "unknown cancellation", "unknown cause"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sessions, active := newTestSessionService(t, "steer-cancel")
			rt, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}, Hooks: hook.Set{StreamMode: hook.StreamIncrementalRetry}})
			if err != nil {
				t.Fatal(err)
			}
			started, finish := make(chan context.Context, 1), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			var requests []*model.Request
			failure := errors.New("independent provider failure")
			var unknown error
			llm := &steerGenerationModel{remote: mode == "provider effect", generate: func(call context.Context, req *model.Request, yield func(*model.StreamEvent, error) bool) {
				requests = append(requests, model.CloneRequest(req))
				if len(requests) > 1 {
					select {
					case <-finish:
					default:
						t.Error("restarted with the previous provider still running")
					}
					yield(model.StreamEventFromResponse(textResponse("corrected", model.Usage{})), nil)
					return
				}
				model.RecordInvocationUsage(call, model.Usage{Reported: true, PromptTokens: 100, CachedInputTokens: 80, CompletionTokens: 3, TotalTokens: 103})
				if !yield(&model.StreamEvent{Type: model.StreamEventPartDelta, PartDelta: &model.PartDelta{Kind: model.PartKindReasoning, TextDelta: "discard thought"}}, nil) || !yield(hookTextDelta("partial"), nil) {
					return
				}
				started <- call
				<-finish
				if mode == "unknown cancellation" || mode == "unknown cause" {
					cause := context.Canceled
					if mode == "unknown cause" {
						cause = context.Cause(call)
					}
					unknown = errorcode.Wrap(errorcode.UnknownOutcome, "outcome unconfirmed", cause)
					yield(nil, unknown)
					return
				}
				if mode == "provider failure" {
					yield(nil, failure)
					return
				}
				if yield(hookTextDelta("late"), nil) {
					yield(model.StreamEventFromResponse(textResponse("partiallate", model.Usage{})), nil)
				}
			}}
			capture := &testSourceCapture{}
			stream := true
			run, err := rt.Run(ctx, agent.RunRequest{
				SessionRef: active.SessionRef, Input: "original", SourceObserver: capture,
				AgentSpec: agent.AgentSpec{
					Model:   model.WithRetry(llm, model.RetryConfig{}),
					Request: agent.ModelRequestOptions{Stream: &stream},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			call := receiveSnapshotValue(t, started)
			mail := agent.Submission{Kind: agent.SubmissionKindAgentCommunication, Actor: session.ActorRef{Kind: session.ActorKindParticipant, ID: "helper"}, Text: "report"}
			for _, sub := range []agent.Submission{mail, {Kind: agent.SubmissionKindConversation, Text: " "}} {
				if err := run.Handle.Submit(sub); err != nil {
					t.Fatal(err)
				}
				if call.Err() != nil {
					t.Fatal("non-user or blank input cancelled provider")
				}
			}
			for _, text := range []string{"withdraw", "clarify"} {
				if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: text, Metadata: map[string]any{"steering_operation_id": text}}); err != nil {
					t.Fatal(err)
				}
			}
			if call.Err() != context.Canceled {
				t.Error("steering did not cancel the in-flight provider")
			}
			if mode == "stop" {
				run.Handle.Cancel()
			}
			release()
			err = run.Handle.WaitCompletion(ctx)
			switch mode {
			case "stop":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("stop: %v", err)
				}
			case "provider effect":
				if !errorcode.Is(err, errorcode.UnknownOutcome) {
					t.Fatalf("provider effect: %v", err)
				}
			case "unknown cancellation", "unknown cause":
				if !errorcode.Is(err, errorcode.UnknownOutcome) || !errors.Is(err, unknown) {
					t.Errorf("lost original unknown outcome: %v", err)
				}
			case "provider failure":
				if !errors.Is(err, failure) {
					t.Errorf("provider failure: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if len(requests) != 2 {
					t.Fatalf("requests=%d, want 2", len(requests))
				}
				if got := requestMessageTexts(requests[1]); !slices.Equal(got, []string{"original", "report\n\nFrom: helper", "withdraw", "clarify"}) {
					t.Fatalf("bad continuation: %q", got)
				}
			}
			if mode != "continue" && len(requests) != 1 {
				t.Errorf("unsafe restart: requests=%d, want 1", len(requests))
			}
			var ids []string
			var partialID, resetID string
			var receipts int
			for _, e := range capture.Events() {
				if strings.Contains(session.EventText(e), "late") || e.Type == session.EventTypeToolCall {
					t.Fatal("late output escaped")
				}
				if session.IsUIOnly(e) && e.Text == "partial" {
					partialID = e.MessageID
				}
				if e.Lifecycle != nil && e.Lifecycle.Status == session.LifecycleStatusModelAttemptReset {
					resetID = session.ModelAttemptResetMessageID(e.Meta)
				}
				if id, ok := e.Meta["steering_operation_id"].(string); ok {
					ids = append(ids, id)
				}
				if session.IsModelInvocationReceipt(e) {
					receipts++
					if receipts == 1 {
						meta := e.Meta["caelis"].(map[string]any)["sdk"].(map[string]any)
						usage := session.UsageSnapshotFromSessionEvent(e)
						t.Logf("first receipt %+v", meta)
						if meta["outcome"] != "cancelled" || usage == nil || usage.TotalTokens != 103 || usage.CachedInputTokens != 80 {
							t.Errorf("incorrect usage %v", meta)
						}
					}
				}
			}
			if receipts != len(requests) {
				t.Fatalf("receipts=%d calls=%d", receipts, len(requests))
			}
			if (mode == "continue" || mode == "provider effect") && (partialID == "" || resetID != partialID) {
				t.Fatalf("reset=%q partial=%q", resetID, partialID)
			}
			if mode == "continue" && !slices.Equal(ids, []string{"withdraw", "clarify"}) {
				t.Fatalf("reset=%q partial=%q input IDs=%q", resetID, partialID, ids)
			}
			if mode != "continue" && len(ids) > 0 {
				t.Errorf("unapplied inputs published: %q", ids)
			}
			loaded, loadErr := sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			var committed []string
			for _, event := range loaded.Events {
				if event.Type == session.EventTypeUser {
					if id, ok := event.Meta["steering_operation_id"].(string); ok {
						committed = append(committed, id)
					}
				}
			}
			if !slices.Equal(committed, ids) {
				t.Errorf("durable steering IDs %q differ from published IDs %q", committed, ids)
			}
		})
	}
}

// The queue can already contain a correction when dispatch begins. A later
// correction during retry backoff must still interrupt the same logical request.
func TestSteerDuringAssemblyThenRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sessions, active := newTestSessionService(t, "steer-retry")
	assembling, resume, retry := make(chan struct{}), make(chan struct{}), make(chan struct{})
	pause := sync.OnceFunc(func() {
		close(assembling)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	})
	rt, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}, Hooks: hook.Set{StreamMode: hook.StreamIncrementalRetry}})
	if err != nil {
		t.Fatal(err)
	}
	var requests [][]string
	driver := &steerGenerationModel{generate: func(_ context.Context, req *model.Request, yield func(*model.StreamEvent, error) bool) {
		requests = append(requests, requestMessageTexts(req))
		if len(requests) == 1 {
			if yield(hookTextDelta("failed attempt"), nil) {
				yield(nil, errorcode.New(errorcode.RateLimited, "busy"))
			}
			return
		}
		yield(model.StreamEventFromResponse(textResponse("done", model.Usage{})), nil)
	}}
	var receipts, resets int
	observer := agent.SourceEventObserverFunc(func(_ context.Context, s agent.SourceEvent) error {
		e := s.Canonical
		if e == nil {
			return nil
		}
		if e.Lifecycle != nil && e.Lifecycle.Status == session.LifecycleStatusModelAttemptReset {
			resets++
			if resets == 1 {
				close(retry)
			}
		}
		if session.IsMirror(e) {
			t.Error("failed attempt became an interrupted reply")
		}
		if session.IsModelInvocationReceipt(e) {
			receipts++
		}
		return nil
	})
	stream := true
	spec := agent.AgentSpec{
		Model:   model.WithRetry(driver, model.RetryConfig{RateLimitMaxRetries: 1, RateLimitBaseDelay: time.Hour, RateLimitMaxDelay: time.Hour}),
		Request: agent.ModelRequestOptions{Stream: &stream},
		ResolveSessionInstructions: func(context.Context, string) (string, func(context.Context) error, error) {
			pause()
			return "fixed", nil, nil
		},
	}
	run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "initial", AgentSpec: spec, SourceObserver: observer})
	if err != nil {
		t.Fatal(err)
	}
	receiveSnapshotValue(t, assembling)
	if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: "first"}); err != nil {
		t.Fatal(err)
	}
	close(resume)
	receiveSnapshotValue(t, retry)
	if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: "second"}); err != nil {
		t.Fatal(err)
	}
	if err := run.Handle.WaitCompletion(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(requests, [][]string{{"initial", "first"}, {"initial", "first", "second"}}) || receipts != 2 || resets != 1 {
		t.Fatalf("requests=%q receipts=%d resets=%d", requests, receipts, resets)
	}
}
