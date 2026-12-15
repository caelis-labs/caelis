package runtime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

func TestTaskReservationDuringUnrelatedHandleRead(t *testing.T) {
	for _, kind := range []string{"command", "subagent"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tm := &taskRuntime{}
			rt := &Runtime{tasks: tm}
			blocked := session.SessionRef{SessionID: "slow"}
			command := &commandTask{sessionRef: blocked, handle: "script"}
			agent := &subagentTask{sessionRef: blocked, metadata: map[string]any{"handle": "script"}}
			mu := &command.mu
			if kind == "command" {
				tm.tasks = map[string]*commandTask{"blocked": command}
			} else {
				tm.subagents = map[string]*subagentTask{"blocked": agent}
				mu = &agent.mu
			}
			reserve := func(ref session.SessionRef, started chan struct{}) <-chan string {
				done := make(chan string, 1)
				go func() {
					close(started)
					if ref.SessionID == "healthy" {
						if rt.HasLiveTasks(ctx, ref) {
							done <- "foreign producer"
							return
						}
						if _, err := tm.resolveTaskHandle(ctx, ref, "script"); err == nil {
							done <- "foreign handle"
							return
						}
					}
					name, err := tm.reserveTaskHandle(ctx, session.Session{}, ref, taskapi.KindCodeMode, "script", "")
					if err != nil {
						name = fmt.Sprint(err)
					}
					done <- name
				}()
				return done
			}
			mu.Lock()
			start := make(chan struct{})
			slow := reserve(blocked, start)
			<-start
			select {
			case got := <-slow:
				mu.Unlock()
				t.Fatalf("read an unavailable task without its lock: %q", got)
			case <-time.After(50 * time.Millisecond):
			}
			peer := reserve(session.SessionRef{SessionID: "healthy"}, make(chan struct{}))
			select {
			case got := <-peer:
				if got != "script" {
					t.Errorf("peer handle=%q", got)
				}
			case <-time.After(time.Second):
				t.Error("a busy task held the global registry across handle allocation")
			}
			mu.Unlock()
			select {
			case got := <-slow:
				if got != "script-2" {
					t.Fatalf("lost local reservation, got %q", got)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

type observedTaskHandleStore struct {
	*sessionfile.TaskStore
	reads [][]string
}

func (s *observedTaskHandleStore) ListTaskHandles(ctx context.Context, ref session.SessionRef, names ...string) ([]string, error) {
	s.reads = append(s.reads, names)
	return s.TaskStore.ListTaskHandles(ctx, ref, names...)
}

func TestTaskHandleIndexChecksPeerReservationsAndWarmsOnce(t *testing.T) {
	store, active, _ := codeModeStore(t)
	records := &observedTaskHandleStore{TaskStore: sessionfile.NewTaskStore(store)}
	tm := newTaskRuntime(nil, records)
	ctx := t.Context()
	commit := func(name string) {
		t.Helper()
		if err := records.Upsert(ctx, &taskapi.Entry{Session: active.SessionRef, TaskID: "id-" + name, Kind: taskapi.KindCodeMode, Handle: name, State: taskapi.StateCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	commit("script")
	for i := 2; i <= 20; i++ {
		commit(fmt.Sprintf("script-%d", i))
	}
	reserve := func(hint, want string) {
		t.Helper()
		kind := taskapi.KindCodeMode
		if hint == "command" {
			kind = taskapi.KindCommand
		}
		got, err := tm.reserveTaskHandle(ctx, active, active.SessionRef, kind, hint, "")
		if err != nil || got != want {
			t.Fatalf("reserve %s got %q, %v, want %q", hint, got, err, want)
		}
	}
	reserve("script", "script-21")
	commit("script-22") // another Runtime won the predicted next name
	reserve("script", "script-23")
	reserve("command", "command")
	reserve("script", "script-24")
	if len(records.reads) != 5 || len(records.reads[1]) != 0 {
		t.Fatalf("expected a single full lookup on cold start, got %v", records.reads)
	}
	for i, read := range records.reads[2:] {
		if len(read) == 0 || len(read) > 8 {
			t.Fatalf("warm query %d read %v", i, read)
		}
	}
}

func TestTaskHandleConcurrentClaimsRemainDistinct(t *testing.T) {
	tm := newTaskRuntime(nil, nil)
	const count = 48
	var wg sync.WaitGroup
	results := make(chan string, count)
	for range count {
		wg.Go(func() {
			name, err := tm.reserveTaskHandle(t.Context(), session.Session{}, session.SessionRef{SessionID: "one"}, taskapi.KindCodeMode, "script", "")
			if err != nil {
				t.Error(err)
			}
			results <- name
		})
	}
	wg.Wait()
	close(results)
	names := map[string]bool{}
	for name := range results {
		if names[name] || name == "" {
			t.Fatalf("bad reservation %q", name)
		}
		names[name] = true
	}
	if !names["script"] || !names["script-48"] {
		t.Errorf("reservations=%v", names)
	}
}
