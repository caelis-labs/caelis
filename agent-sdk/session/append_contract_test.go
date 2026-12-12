package session_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/session/memory"
)

type appendContractStore interface {
	session.ManagedService
	session.PagedReader
	session.EventBatchStateService
}

func newAppendContractStore(t *testing.T, backend string, nextID func() string) appendContractStore {
	t.Helper()
	if backend == "file" {
		return sdkctx.UseLogicalFileStore(t, file.NewStore(file.Config{RootDir: t.TempDir(), EventIDGenerator: nextID}))
	}
	return inmemory.NewStore(inmemory.Config{EventIDGenerator: nextID})
}

func TestStoreAppendIdentityAcrossBatches(t *testing.T) {
	for _, backend := range []string{"memory", "file"} {
		t.Run(backend, func(t *testing.T) {
			ids := []string{" first ", "second", "second", "third"}
			nextID := func() string {
				id := ids[0]
				ids = ids[1:]
				return id
			}
			store := newAppendContractStore(t, backend, nextID)
			ctx := t.Context()
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			event := func(id, key, text string) *session.Event {
				message := model.NewTextMessage(model.RoleUser, text)
				return &session.Event{ID: id, IdempotencyKey: key, Type: session.EventTypeUser, Message: &message}
			}
			appendBatch := func(events ...*session.Event) ([]*session.Event, error) {
				return store.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: active.SessionRef, Events: events})
			}
			first, err := appendBatch(event("first", "k1", "one"))
			if err != nil {
				t.Fatal(err)
			}
			first[0].Message.Parts[0].Text.Text = "caller mutation"
			if _, err := appendBatch(event("aborted", "unused", "discard"), event("first", "k1", "conflict")); !errors.Is(err, session.ErrEventConflict) {
				t.Fatalf("conflicting batch returned %v", err)
			}
			got, err := appendBatch(
				event("", "k2", "two"), event("", "k3", "three"),
				event("other", "k1", "one"), event("retry", "k2", "two"),
				event("aborted", "unused", "committed"),
			)
			if err != nil || len(got) != 5 {
				t.Fatalf("mixed batch returned %d events, %v", len(got), err)
			}
			for i, want := range []struct {
				id  string
				seq uint64
			}{{"second", 2}, {"third", 3}, {"first", 1}, {"second", 2}, {"aborted", 4}} {
				if got[i].ID != want.id || got[i].Seq != want.seq {
					t.Fatalf("event %d = %q/%d, want %q/%d", i, got[i].ID, got[i].Seq, want.id, want.seq)
				}
			}
			got[0].Message.Parts[0].Text.Text = "changed receipt"
			if got[3].Message.TextContent() != "two" {
				t.Fatal("two results for the same event share mutable data")
			}
			if _, err := appendBatch(event("different", "k2", "conflict")); !errors.Is(err, session.ErrEventConflict) {
				t.Fatalf("conflicting key returned %v", err)
			}
			loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil || len(loaded.Events) != 4 || loaded.Session.Revision != active.Revision+2 {
				t.Fatalf("committed %d events at revision %d, %v", len(loaded.Events), loaded.Session.Revision, err)
			}
			if loaded.Events[0].Message.TextContent() != "one" || loaded.Events[1].Message.TextContent() != "two" {
				t.Fatal("changing append results also changed committed history")
			}
			empty, err := store.AppendEventsAndUpdateState(ctx, session.AppendEventsAndUpdateStateRequest{
				SessionRef: active.SessionRef, TransactionID: "state-only", MutationDigest: "cursor=4",
				UpdateState: func(_ []*session.Event, state map[string]any) (map[string]any, error) {
					state["cursor"] = 4
					return state, nil
				},
			})
			if err != nil || empty == nil || len(empty) != 0 {
				t.Fatalf("state-only result = %#v, %v", empty, err)
			}
		})
	}
}

func TestStoreEventsPageStreamsCanonicalAndMirrorBySequence(t *testing.T) {
	for _, backend := range []string{"memory", "file"} {
		t.Run(backend, func(t *testing.T) {
			store := newAppendContractStore(t, backend, nil)
			ctx := t.Context()
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "user-1"})
			if err != nil {
				t.Fatal(err)
			}
			appendEvent := func(event *session.Event) {
				t.Helper()
				if _, err := store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, Event: event}); err != nil {
					t.Fatal(err)
				}
			}
			user := model.NewTextMessage(model.RoleUser, "one")
			appendEvent(&session.Event{ID: "canonical-1", Type: session.EventTypeUser, Message: &user})
			appendEvent(&session.Event{ID: "mirror-2", Type: session.EventTypeAssistant, Visibility: session.VisibilityMirror, Protocol: &session.EventProtocol{
				Method: session.ProtocolMethodSessionUpdate,
				Update: &session.ProtocolUpdate{SessionUpdate: string(session.ProtocolUpdateTypeAgentMessage), Content: session.ProtocolTextContent("child")},
			}})
			appendEvent(&session.Event{ID: "journal-3", Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "prepared"}})
			assistant := model.NewTextMessage(model.RoleAssistant, "four")
			appendEvent(&session.Event{ID: "canonical-4", Type: session.EventTypeAssistant, Message: &assistant})

			first, err := store.EventsPage(ctx, session.EventPageRequest{SessionRef: active.SessionRef, Limit: 2, Visibility: session.EventPageClientReplay})
			if err != nil {
				t.Fatal(err)
			}
			if len(first.Events) != 2 || first.Events[0].ID != "canonical-1" || first.Events[1].ID != "mirror-2" || !first.HasMore || first.NextSeq != 3 {
				t.Fatalf("first page = %#v", first)
			}
			second, err := store.EventsPage(ctx, session.EventPageRequest{SessionRef: active.SessionRef, AfterSeq: first.NextSeq, Limit: 2, Visibility: session.EventPageClientReplay})
			if err != nil {
				t.Fatal(err)
			}
			if len(second.Events) != 1 || second.Events[0].ID != "canonical-4" || second.HasMore || second.NextSeq != 4 {
				t.Fatalf("second page = %#v", second)
			}
			hidden, err := store.EventsPage(ctx, session.EventPageRequest{SessionRef: active.SessionRef, AfterSeq: 1, ThroughSeq: 3})
			if err != nil || len(hidden.Events) != 0 || hidden.HasMore || hidden.NextSeq != 3 {
				t.Fatalf("filtered page = %#v, %v", hidden, err)
			}
			beyond, err := store.EventsPage(ctx, session.EventPageRequest{SessionRef: active.SessionRef, AfterSeq: ^uint64(0)})
			if err != nil || len(beyond.Events) != 0 || beyond.HasMore || beyond.NextSeq != ^uint64(0) {
				t.Fatalf("past end = %#v, %v", beyond, err)
			}
		})
	}
}

// Keep the history length independent of the benchmark iteration count.
// Each operation starts a session and appends 32 full turns one event at a time.
func BenchmarkMemoryConversation(b *testing.B) {
	var events []*session.Event
	for n := range 32 {
		user := model.NewTextMessage(model.RoleUser, "What changed?")
		reply := model.NewTextMessage(model.RoleAssistant, "The readings are unchanged.")
		events = append(events,
			&session.Event{ID: fmt.Sprintf("question-%d", n), Type: session.EventTypeUser, Message: &user},
			&session.Event{ID: fmt.Sprintf("answer-%d", n), Type: session.EventTypeAssistant, Message: &reply},
		)
	}
	for b.Loop() {
		store := inmemory.NewStore(inmemory.Config{})
		active, err := store.StartSession(b.Context(), session.StartSessionRequest{AppName: "test", UserID: "owner"})
		if err != nil {
			b.Fatal(err)
		}
		for i, event := range events {
			got, err := store.AppendEvent(b.Context(), session.AppendEventRequest{SessionRef: active.SessionRef, Event: event})
			if err != nil || got.Seq != uint64(i+1) {
				b.Fatalf("event %d = %v, %v", i, got, err)
			}
		}
	}
}

func BenchmarkMemoryStoreHistory(b *testing.B) {
	for _, size := range []int{16, 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			store := inmemory.NewStore(inmemory.Config{})
			ctx := b.Context()
			active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "owner"})
			if err != nil {
				b.Fatal(err)
			}
			var events []*session.Event
			for n := range size {
				message := model.NewTextMessage(model.RoleUser, "find the latest state")
				events = append(events, &session.Event{ID: fmt.Sprint(n), IdempotencyKey: fmt.Sprintf("key-%d", n), Type: session.EventTypeUser, Message: &message})
			}
			if _, err := store.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: active.SessionRef, Events: events}); err != nil {
				b.Fatal(err)
			}
			b.Run("retry", func(b *testing.B) {
				for b.Loop() {
					got, err := store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: active.SessionRef, Event: events[0]})
					if err != nil || got.Seq != 1 {
						b.Fatalf("retry = %v, %v", got, err)
					}
				}
			})
			b.Run("tail", func(b *testing.B) {
				for b.Loop() {
					got, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef, Limit: 1})
					if err != nil || len(got.Events) != 1 || got.Events[0].Seq != uint64(size) {
						b.Fatalf("tail = %v, %v", got.Events, err)
					}
				}
			})
		})
	}
}
