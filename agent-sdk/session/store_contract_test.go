package session_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/session/memory"
)

type appendContractStore interface {
	session.ManagedService
	session.PagedReader
	session.EventBatchStateService
}

// Reopen uses the same database in a fresh file Store. The in-memory
// backend has no durable representation outside the original Store.
func newAppendContractStore(t *testing.T, backend string, nextID func() string) (appendContractStore, func() appendContractStore) {
	t.Helper()
	if backend == "file" {
		cfg := file.Config{RootDir: t.TempDir(), EventIDGenerator: nextID}
		open := func() appendContractStore { return sdkctx.UseLogicalFileStore(t, file.NewStore(cfg)) }
		return open(), open
	}
	store := inmemory.NewStore(inmemory.Config{EventIDGenerator: nextID})
	return store, func() appendContractStore { return store }
}

func TestStoreCreationBoundSession(t *testing.T) {
	for _, backend := range []string{"memory", "file"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store, reopen := newAppendContractStore(t, backend, nil)
			inherit := false
			req := session.StartSessionRequest{
				AppName: " app ", UserID: " owner ", Workspace: session.WorkspaceRef{Key: " workspace "}, Title: "original",
				ExecutionConfig: &sandbox.ExecutionConfig{Environment: sandbox.EnvironmentConfig{
					Inherit: &inherit, Set: map[string]string{"APP_MODE": "test", "HIDDEN": "must stay out of context"}, Unset: []string{"SECRET"},
				}},
			}
			active, err := store.StartSession(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if active.AppName != "app" || active.UserID != "owner" || active.WorkspaceKey != "workspace" || active.SessionID == "" {
				t.Fatalf("created identity = %+v", active.SessionRef)
			}
			message := model.NewTextMessage(model.RoleUser, "runtime-authored turn input")
			if _, err := store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, Event: &session.Event{Type: session.EventTypeUser, Message: &message}}); err != nil {
				t.Fatal(err)
			}
			req.ExecutionConfig.Environment.Set["APP_MODE"] = "changed input"
			*req.ExecutionConfig.Environment.Inherit = true
			active.ExecutionConfig.Environment.Unset[0] = "changed result"
			store = reopen()
			loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Session.ExecutionConfig == nil {
				t.Fatal("missing creation-bound execution config")
			}
			env := loaded.Session.ExecutionConfig.Environment
			if env.Inherit == nil || *env.Inherit || env.Set["APP_MODE"] != "test" || !slices.Equal(env.Unset, []string{"SECRET"}) {
				t.Fatalf("creation-bound environment = %#v", env)
			}
			if len(loaded.Events) != 1 {
				t.Fatalf("replayed events = %d", len(loaded.Events))
			}
			if replayed, ok := session.ModelMessageOf(loaded.Events[0]); !ok || !reflect.DeepEqual(replayed, message) {
				t.Fatalf("replayed model context = %#v, want only canonical input", replayed)
			}
			req.PreferredSessionID = active.SessionID
			req.Title = "ignored on reuse"
			req.ExecutionConfig = sandbox.CloneExecutionConfig(loaded.Session.ExecutionConfig)
			for _, tc := range []struct {
				name   string
				change func(*session.StartSessionRequest)
			}{
				{"app", func(r *session.StartSessionRequest) { r.AppName = "other" }},
				{"user", func(r *session.StartSessionRequest) { r.UserID = "other" }},
				{"workspace", func(r *session.StartSessionRequest) { r.Workspace.Key = "other" }},
				{"execution", func(r *session.StartSessionRequest) { r.ExecutionConfig.Environment.Set["APP_MODE"] = "changed" }},
			} {
				conflict := req
				conflict.ExecutionConfig = sandbox.CloneExecutionConfig(req.ExecutionConfig)
				tc.change(&conflict)
				if got, err := store.StartSession(ctx, conflict); !errors.Is(err, session.ErrInvalidSession) || got.SessionID != "" {
					t.Fatalf("different %s returned %q, %v", tc.name, got.SessionID, err)
				}
			}
			if reused, err := store.StartSession(ctx, req); err != nil || reused.SessionRef != active.SessionRef || reused.Title != active.Title {
				t.Fatalf("same identity returned %#v, %v", reused, err)
			}
		})
	}
}

func TestStoreAppendEventCASAndStableIdentity(t *testing.T) {
	for _, backend := range []string{"memory", "file"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store, reopen := newAppendContractStore(t, backend, nil)
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			appendMessage := func(revision uint64, id, text string, withText bool) (*session.Event, error) {
				message := model.NewTextMessage(model.RoleUser, text)
				event := &session.Event{ID: id, Type: session.EventTypeUser, Message: &message}
				if withText {
					event.Text = text
				}
				return store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, ExpectedRevision: &revision, Event: event})
			}
			first, err := appendMessage(0, "stable", "same", false)
			if err != nil || first.Seq != 1 {
				t.Fatalf("first = %+v, %v", first, err)
			}
			if _, err := appendMessage(0, "other", "same", false); !errors.Is(err, session.ErrRevisionConflict) {
				t.Fatalf("stale append = %v", err)
			}
			store = reopen()
			retried, err := appendMessage(1, "stable", "same", true)
			if err != nil || retried.Seq != first.Seq {
				t.Fatalf("retry = %+v, %v", retried, err)
			}
			if _, err := appendMessage(1, "stable", "changed", false); !errors.Is(err, session.ErrEventConflict) {
				t.Fatalf("changed payload = %v", err)
			}
			loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil || loaded.Session.Revision != 1 || len(loaded.Events) != 1 {
				t.Fatalf("after conflict: revision %d events %d, %v", loaded.Session.Revision, len(loaded.Events), err)
			}
		})
	}
}

func TestStoreTransactionIdentityAcrossRetries(t *testing.T) {
	for _, backend := range []string{"memory", "file"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store, reopen := newAppendContractStore(t, backend, nil)
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			event := func(text string) *session.Event {
				message := model.NewTextMessage(model.RoleUser, text)
				return &session.Event{ID: text, IdempotencyKey: "fact:" + text, Type: session.EventTypeUser, Message: &message}
			}
			for i, name := range []string{"compound", "state-only"} {
				expected := uint64(i)
				calls := 0
				req := session.AppendEventsAndUpdateStateRequest{
					SessionRef: active.SessionRef, ExpectedRevision: &expected, TransactionID: name, MutationDigest: "v1",
					UpdateState: func(_ []*session.Event, state map[string]any) (map[string]any, error) {
						calls++
						state[name] = float64(calls)
						return state, nil
					},
				}
				if name == "compound" {
					req.Events = []*session.Event{event("original")}
				}
				for attempt := range 2 {
					got, err := store.AppendEventsAndUpdateState(ctx, req)
					if err != nil || got == nil || len(got) != len(req.Events) {
						t.Fatalf("%s attempt %d: %#v, %v", name, attempt, got, err)
					}
					store = reopen()
				}
				changed := req
				if name == "compound" {
					changed.Events = []*session.Event{event("changed")}
				} else {
					changed.MutationDigest = "v2"
				}
				var conflict *session.EventConflictError
				if _, err := store.AppendEventsAndUpdateState(ctx, changed); !errors.As(err, &conflict) {
					t.Fatalf("changed %s using original transaction ID = %v", name, err)
				}
				loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
				if err != nil || calls != 1 || loaded.State[name] != float64(1) || loaded.Session.Revision != expected+1 || len(loaded.Events) != 1 {
					t.Fatalf("%s calls %d revision %d state %#v events %d, %v", name, calls, loaded.Session.Revision, loaded.State, len(loaded.Events), err)
				}
			}
		})
	}
}
