package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
)

type invocationFaultStore struct {
	*sessionfile.Store
	failAt         int
	kind           string
	writes         int
	first          session.AppendEventRequest
	worker         session.SessionRef
	receiptElapsed time.Duration
	receiptErr     error
	cancelRepair   context.CancelFunc
}

func (s *invocationFaultStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	if !session.IsModelInvocationReceipt(req.Event) {
		return s.Store.AppendEvent(ctx, req)
	}
	s.writes++
	if s.kind == "cancel during repair" {
		s.cancelRepair()
		return nil, ctx.Err()
	}
	if s.writes == s.failAt {
		s.first = req
		s.first.Event = session.CloneEvent(req.Event)
		if s.kind == "blocked worker" {
			return s.appendDuringWorker(ctx, req)
		}
		switch s.kind {
		case "before", "lost repair", "persistent", "unreadable":
			return nil, context.DeadlineExceeded
		case "conflict":
			req.Event = session.CloneEvent(req.Event)
			req.Event.Invocation.Model = "different"
		case "unconfirmed":
			return nil, &session.CommittedError{Err: context.DeadlineExceeded}
		}
	} else if s.first.Event != nil && req.Event.ID == s.first.Event.ID {
		if req.ExpectedRevision == nil || req.MutationGuard != s.first.MutationGuard || req.SessionRef != s.first.SessionRef || !reflect.DeepEqual(req.Event, s.first.Event) {
			return nil, errors.New("receipt repair changed the attempt or its fence")
		}
		if s.kind == "persistent" {
			return nil, context.DeadlineExceeded
		}
	}
	saved, err := s.Store.AppendEvent(ctx, req)
	if err != nil {
		return saved, err
	}
	if s.writes == s.failAt || s.kind == "lost repair" && s.first.Event != nil && req.Event.ID == s.first.Event.ID {
		if s.kind == "committed" {
			return saved, &session.CommittedError{Err: context.DeadlineExceeded}
		}
		return nil, context.DeadlineExceeded
	}
	return saved, nil
}

// Start the competing transaction only once the model has completed. The
// first real deadline at this cut belongs to receipt persistence. The input
// has already committed and no tool effect has yet been released.
func (s *invocationFaultStore) appendDuringWorker(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	worker, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() {
		_, err := s.UpdateState(worker, session.UpdateStateRequest{SessionRef: s.worker, Update: func(state map[string]any) (map[string]any, error) {
			close(entered)
			<-resume
			return state, nil
		}})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		return nil, fmt.Errorf("Worker did not enter transaction: %w", err)
	case <-ctx.Done():
		close(resume)
		return nil, ctx.Err()
	}
	start := time.Now()
	saved, err := s.Store.AppendEvent(ctx, req)
	s.receiptElapsed, s.receiptErr = time.Since(start), err
	close(resume)
	return saved, errors.Join(err, <-done)
}

func (s *invocationFaultStore) EventReceipt(ctx context.Context, ref session.SessionRef, id string) (*session.Event, error) {
	if s.kind == "unreadable" && s.first.Event != nil && s.first.Event.ID == id {
		return nil, session.ErrUnreadableSession
	}
	return s.Store.EventReceipt(ctx, ref, id)
}

func TestInvocationReceiptDeadlineNeverRepeatsModelOrTool(t *testing.T) {
	for _, tc := range []struct {
		failure    string
		at, writes int
		fail       bool
	}{
		{"blocked worker", 1, 2, false}, {"before", 1, 3, false}, {"lost", 1, 2, false}, {"committed", 2, 2, false}, {"lost repair", 2, 3, false},
		{"persistent", 2, 3, true}, {"conflict", 2, 2, true}, {"unconfirmed", 1, 1, true}, {"unreadable", 1, 1, true},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			root := t.TempDir()
			store := &invocationFaultStore{Store: sessionfile.NewStore(sessionfile.Config{RootDir: root}), kind: tc.failure, failAt: tc.at}
			start := func(id string) session.Session {
				s, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "test", UserID: "user", PreferredSessionID: id})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			active := start("resident")
			if tc.failure == "blocked worker" {
				// Many prior journal records make the startup, append and authorization
				// paths real without sending historical accounting data to the model.
				var history []*session.Event
				for i := range 2048 {
					history = append(history, session.NewModelInvocationReceipt(model.Invocation{ID: fmt.Sprintf("history-%d", i), Provider: "fixture", Model: "prior"}, "chat"))
				}
				if _, err := store.AppendEvents(t.Context(), session.AppendEventsRequest{SessionRef: active.SessionRef, Events: history}); err != nil {
					t.Fatal(err)
				}
				worker := start("worker")
				store.worker = worker.SessionRef
			}
			var effects atomic.Int32
			action := tool.NamedTool{Def: tool.Definition{Name: "WriteOnce", InputSchema: map[string]any{"type": "object"}}, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
				effects.Add(1)
				return tool.Result{Content: []tool.ContentBlock{tool.Text("effect receipt")}}, nil
			}}
			driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
				if i == 0 {
					return []model.ToolCall{{ID: "effect", Name: "WriteOnce", Args: "{}"}}
				}
				return nil
			}}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			run, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "invoke once", AgentSpec: agent.AgentSpec{Model: driver, Tools: []tool.Tool{action}}})
			if err != nil {
				t.Fatal(err)
			}
			err = run.Handle.WaitCompletion(ctx)
			if tc.failure == "blocked worker" {
				t.Logf("first model receipt=%s err=%v, model requests=%d, effects=%d", store.receiptElapsed, store.receiptErr, len(driver.requests), effects.Load())
				if store.receiptElapsed == 0 || store.receiptErr != nil {
					t.Fatal("unrelated worker blocked accounting")
				}
			}
			if !tc.fail && err != nil || tc.fail && !errors.Is(err, context.DeadlineExceeded) || store.writes != tc.writes {
				t.Fatalf("receipt writes %d, want %d; completion %v", store.writes, tc.writes, err)
			}
			if tc.failure == "unconfirmed" || tc.failure == "unreadable" {
				if len(driver.requests) != 1 || effects.Load() != 0 {
					t.Fatal("unconfirmed attempt permitted dispatch")
				}
				return
			}
			if len(driver.requests) != 2 || effects.Load() != 1 {
				t.Fatalf("model=%d tool=%d", len(driver.requests), effects.Load())
			}
			if tc.fail {
				return
			}
			reopened := sessionfile.NewStore(sessionfile.Config{RootDir: root})
			events, err := reopened.Events(ctx, session.EventsRequest{SessionRef: active.SessionRef, IncludeTransient: true})
			if err != nil {
				t.Fatal(err)
			}
			attempts := 0
			for _, e := range events {
				if session.IsModelInvocationReceipt(e) && !strings.HasPrefix(e.ID, "history-") {
					attempts++
				}
			}
			pairs, err := session.PairToolFacts(events)
			if err != nil || attempts != 2 || len(pairs) != 1 || pairs[0].Result == nil || pairs[0].Result.Tool.Outcome != session.ToolOutcomeSucceeded {
				t.Fatalf("reopened receipts: attempts=%d pairs=%d err=%v", attempts, len(pairs), err)
			}
		})
	}
}

func TestInvocationReceiptRespectsCancellation(t *testing.T) {
	files, active, _ := codeModeStore(t)
	store := &invocationFaultStore{Store: files}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	event := session.NewModelInvocationReceipt(model.Invocation{ID: "cancelled", Provider: "fixture", Model: "one"}, "chat")
	req := session.AppendEventRequest{SessionRef: active.SessionRef, Event: event}
	if _, err := session.ReconcileInvocationReceipt(ctx, store, req, context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) || store.writes != 0 {
		t.Fatalf("cancelled caller repaired an absent attempt: writes=%d err=%v", store.writes, err)
	}
	live, stop := context.WithCancel(t.Context())
	defer stop()
	interrupted := &invocationFaultStore{Store: files, kind: "cancel during repair", cancelRepair: stop}
	if _, err := session.ReconcileInvocationReceipt(live, interrupted, req, context.DeadlineExceeded); !errors.Is(err, context.Canceled) || interrupted.writes != 1 {
		t.Fatalf("repair ignored cancellation: writes=%d err=%v", interrupted.writes, err)
	}
	if _, err := files.AppendEvent(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got, err := session.ReconcileInvocationReceipt(ctx, store, req, context.DeadlineExceeded); err != nil || got == nil || got.ID != event.ID || store.writes != 0 {
		t.Fatalf("committed cancellation was not confirmed: writes=%d err=%v", store.writes, err)
	}
}

type scriptReceiptStore struct {
	*sessionfile.Store
	attempts    int
	failKind    session.EventType
	afterCommit bool
}

func (s *scriptReceiptStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	if e := req.Event; e.Type == s.failKind && e.Tool != nil && e.Tool.Name == "docs__read" {
		s.attempts++
		if s.attempts == 1 {
			if s.afterCommit {
				if _, err := s.Store.AppendEvent(ctx, req); err != nil {
					return nil, err
				}
			}
			return nil, context.DeadlineExceeded
		}
		if req.ExpectedRevision == nil {
			return nil, errors.New("nested receipt lost its revision")
		}
	}
	return s.Store.AppendEvent(ctx, req)
}

func TestNestedScriptReceiptDeadlineDoesNotReplayHostRequest(t *testing.T) {
	for _, kind := range []session.EventType{session.EventTypeToolCall, session.EventTypeToolResult} {
		t.Run(string(kind), func(t *testing.T) {
			t.Run("before-commit", func(t *testing.T) { checkNestedDeadline(t, kind, false) })
			t.Run("after-commit", func(t *testing.T) { checkNestedDeadline(t, kind, true) })
		})
	}
}

func checkNestedDeadline(t *testing.T, kind session.EventType, afterCommit bool) {
	files, active, _ := codeModeStore(t)
	store := &scriptReceiptStore{Store: files, failKind: kind, afterCommit: afterCommit}
	source := &runtimeDeferredSource{}
	var effects atomic.Int32
	def := fixtureMCPDefinition("fixture")
	def.InputSchema = map[string]any{"type": "object"}
	source.publish(tool.NamedTool{Def: def, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
		effects.Add(1)
		return tool.Result{Content: []tool.ContentBlock{tool.Text("delegated once")}}, nil
	}})
	driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
		if i == 0 {
			return h1Script("return await docs.read({});")
		}
		return nil
	}}
	runCodeMode(t, store, active, agent.AgentSpec{Model: driver, DeferredTools: source, Tools: []tool.Tool{&codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}}}}, nil, nil)
	want := 2
	if afterCommit {
		want = 1
	}
	if effects.Load() != 1 || store.attempts != want || len(driver.requests) != 2 {
		t.Fatalf("effects=%d receipt attempts=%d model requests=%d", effects.Load(), store.attempts, len(driver.requests))
	}
	events, err := store.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef, IncludeTransient: true})
	if err != nil {
		t.Fatal(err)
	}
	intents, nested, script := 0, 0, 0
	for _, e := range events {
		if e.Type == session.EventTypeToolCall && e.Tool != nil && e.Tool.Name == "docs__read" {
			intents++
		}
		if e.Type != session.EventTypeToolResult || e.Tool == nil || e.Tool.Outcome != session.ToolOutcomeSucceeded {
			continue
		}
		switch e.Tool.Name {
		case "docs__read":
			nested++
		case codemode.ToolName:
			script++
		}
	}
	if intents != 1 || nested != 1 || script != 1 {
		t.Fatalf("intents=%d nested=%d script=%d", intents, nested, script)
	}
}
