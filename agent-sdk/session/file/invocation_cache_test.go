package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func windowInput(id, text string) *session.Event {
	msg := model.NewTextMessage(model.RoleUser, text)
	return &session.Event{ID: id, Type: session.EventTypeUser, Message: &msg}
}

func TestInvocationCacheFollowsValidatedPrefix(t *testing.T) {
	ctx := t.Context()
	writer, active := newEventPageIndexFixture(t, 100)
	ref := active.SessionRef
	add := func(events ...*session.Event) *session.Event {
		t.Helper()
		all, err := writer.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return all[len(all)-1]
	}
	through := add(windowInput("remember", "first text"), windowInput("omit", "old text"))
	cut := &session.Event{ID: "cut", Type: session.EventTypeCompact, Text: "summary", Meta: map[string]any{
		session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
			ContractVersion: 1, SummarizedThroughSeq: through.Seq, SummarizedThroughID: through.ID, RetainedInputIDs: []string{"remember"},
		}),
	}}
	add(windowInput("between", "late text"), cut, windowInput("active", "live text"))
	store := newLogicalTestStore(t, Config{RootDir: writer.rootDir})
	store.eventLogCacheMaxBytes = 8 << 10
	path, err := store.resolveWritePath(active)
	if err != nil {
		t.Fatal(err)
	}
	log := eventLogPath(path)
	load := func(ids ...string) []*session.Event {
		t.Helper()
		w, err := store.LoadInvocationSession(ctx, ref)
		if err != nil || w.Prefix == nil || len(w.Events) != len(ids) {
			t.Fatalf("loaded %d events, wanted %v: %v", len(w.Events), ids, err)
		}
		for i, id := range ids {
			if w.Events[i].ID != id {
				t.Fatalf("event %d = %s, want %s", i, w.Events[i].ID, id)
			}
		}
		return w.Events
	}
	cached := func(id string) *session.Event {
		t.Helper()
		store.cacheMu.Lock()
		defer store.cacheMu.Unlock()
		index := store.eventAppendIndexes[log]
		if index == nil || index.window == nil {
			t.Fatal("missing bounded invocation source")
		}
		for _, e := range index.window.events {
			if e.ID == id {
				return e
			}
		}
		t.Fatalf("missing cached item %q", id)
		return nil
	}
	first := load("remember", "between", "cut", "active")
	saved := cached("active")
	first[3].Message = nil
	first[2].Meta = nil
	before, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	call := &session.Event{ID: "call", Type: session.EventTypeToolCall, Tool: &session.EventTool{ID: "screen", Name: "screenshot", Status: "pending"}}
	result := testBoundResult(call)
	result.Tool.Result.Content = []tool.ContentBlock{tool.StructuredContent{Value: largeJournalResult()}}
	add(call, result, windowInput("peer", "another message"))
	second := load("remember", "between", "cut", "active", "call", "call-result", "peer")
	if got := second[5].Tool.Result.Content[0].(tool.StructuredContent).Value; !bytes.Equal(got, largeJournalResult()) {
		t.Fatal("over-budget tool output changed during invocation assembly")
	}
	if saved != cached("active") || session.EventText(second[3]) != "live text" || second[2].Meta == nil {
		t.Fatal("caller mutation changed a reused source, or peer append invalidated it")
	}
	// Simulate a recovered shorter log, then a same-sized replacement
	// reusing the same IDs and physical offsets.
	if err := os.Truncate(log, int64(len(before))); err != nil {
		t.Fatal(err)
	}
	load("remember", "between", "cut", "active")
	replaced := bytes.ReplaceAll(before, []byte("live text"), []byte("next text"))
	if err := os.WriteFile(log+".new", replaced, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(log+".new", log); err != nil {
		t.Fatal(err)
	}
	after := load("remember", "between", "cut", "active")
	if session.EventText(after[3]) != "next text" || session.EventText(second[3]) != "live text" {
		t.Fatal("replacement with identical offsets reused old model input")
	}
	// In-place rewrite outside the tail is rejected by the snapshot check.
	newest := bytes.ReplaceAll(replaced, []byte("first text"), []byte("other text"))
	if err := os.WriteFile(log, newest, 0600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(log, then, then); err != nil {
		t.Fatal(err)
	}
	if current := load("remember", "between", "cut", "active"); session.EventText(current[0]) != "other text" {
		t.Fatal("retained input survived a rewrite")
	}
}

func TestInvocationCacheSharesBudgetAcrossSessions(t *testing.T) {
	ctx := t.Context()
	s := newLogicalTestStore(t, Config{RootDir: t.TempDir()})
	s.eventLogCacheMaxBytes = 4096
	var refs []session.SessionRef
	for i := range 12 {
		active, err := s.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "user"})
		if err != nil {
			t.Fatal(err)
		}
		ref := active.SessionRef
		refs = append(refs, ref)
		var items []*session.Event
		if i%3 != 0 {
			items = append(items, windowInput("large", strings.Repeat("x", 4800)))
		}
		items = append(items, windowInput("shared", fmt.Sprintf("input %d", i)))
		if _, err = s.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, Events: items}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(i int) {
		t.Helper()
		w, err := s.LoadInvocationSession(ctx, refs[i])
		want := 1
		if i%3 != 0 {
			want++
		}
		if err != nil || len(w.Events) != want || session.EventText(w.Events[want-1]) != fmt.Sprintf("input %d", i) {
			t.Errorf("Session %d returned wrong source: %v", i, err)
			return
		}
		s.cacheMu.Lock()
		defer s.cacheMu.Unlock()
		size := s.eventLogCacheBytes
		for _, index := range s.eventAppendIndexes {
			if w := index.window; w != nil {
				if w.size > s.eventLogCacheLimitBytes()/2 {
					t.Error("single Session exceeded its share")
				}
				size += w.size
				for _, e := range w.events {
					if e.ID == "large" {
						t.Error("retained over-budget payload")
					}
				}
			}
		}
		if size > s.eventLogCacheLimitBytes() {
			t.Errorf("decoded budget exceeded: %d", size)
		}
	}
	var group sync.WaitGroup
	for i := range refs {
		group.Go(func() {
			for range 3 {
				check(i)
			}
		})
	}
	group.Wait()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.LoadInvocationSession(canceled, refs[1]); !errors.Is(err, context.Canceled) {
		t.Fatalf("cached read ignored cancellation: %v", err)
	}
	check(1)
}
