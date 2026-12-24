package taskstream

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/task"
)

func TestCommandPreviewSlowReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entry := taskStreamTestEntry("session-1", "task-1", task.KindCommand)
	entry.State = task.StateRunning
	entry.Running = true
	spool := newTaskStreamTestSpool(t)
	rec := NewRecorder(spool, nil)
	defer rec.Close(context.Background())
	o := rec.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: "task-1", Kind: task.KindCommand, TerminalID: "turn-1", StartsAtTaskOrigin: true})
	emit := func(e task.OutputEvent) {
		t.Helper()
		if err := o.ObserveTaskOutput(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for range 2048 {
		emit(task.OutputEvent{Text: "older\n", Running: true})
	}
	svc := newTaskStreamTestService(t, newTaskStreamTestStore(entry), spool, rec)
	sub, err := svc.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Preview: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Subscription.Close()
	for _, text := range []string{"a\r", "\nb\nc\nd\nstart\r\x1b[", "31mend\x1b[0m"} {
		emit(task.OutputEvent{Text: text, Running: true})
	}
	exit := 17
	emit(task.OutputEvent{Closed: true, State: "failed", ExitCode: &exit})
	var last *Frame
	pages := 0
	for d := range sub.Subscription.Deliveries() {
		if d.Source != SourceReplacement || d.NextCursor != "" {
			t.Fatal(d)
		}
		if d.Kind == DeliveryReplacePage {
			last = d.Records[0].Frame
			pages++
		}
	}
	if sub.Subscription.Err() != nil || pages > 2 || last == nil || !last.Preview || !last.Closed || last.Text != "a\nb\nc\nd\nend" || last.ExitCode == nil || *last.ExitCode != exit {
		t.Fatalf("pages %d frame %+v err %v", pages, last, sub.Subscription.Err())
	}
}

func TestCommandPreviewRestart(t *testing.T) {
	entry := taskStreamTestEntry("session-1", "task-1", task.KindCommand)
	entry.Result = map[string]any{"result": "old\n1\n2\n3\n4\n5", "exit_code": 17}
	sp := newTaskStreamTestSpool(t)
	svc := newTaskStreamTestService(t, newTaskStreamTestStore(entry), sp, NewRecorder(sp, nil))
	sub, err := svc.Subscribe(t.Context(), Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Preview: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Subscription.Close()
	var f *Frame
	for d := range sub.Subscription.Deliveries() {
		if d.Kind == DeliveryReplacePage {
			f = d.Records[0].Frame
		}
	}
	if f == nil || !f.Preview || f.Text != "1\n2\n3\n4\n5" || f.ExitCode == nil || *f.ExitCode != 17 {
		t.Fatalf("restart %+v", f)
	}
}

func TestCodeModeFallbackWakesOnCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entry := taskStreamTestEntry("session-1", "task-1", task.KindCodeMode)
	entry.State = task.StateRunning
	entry.Running = true
	tasks := newTaskStreamTestStore(entry)
	directory := NewDirectoryIndex()
	svc, err := New(Config{Tasks: tasks, Directory: directory, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret, Spool: newTaskStreamTestSpool(t)})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := svc.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Preview: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Subscription.Close()
	if initial := <-sub.Subscription.Deliveries(); initial.Kind != DeliveryStatus {
		t.Fatal(initial)
	}
	entry.State = task.StateCompleted
	entry.Running = false
	const receipt = `{"content":[]}`
	entry.Result = map[string]any{"tool_result_json": receipt}
	if err := tasks.Upsert(ctx, entry); err != nil {
		t.Fatal(err)
	}
	directory.Notify(entry)
	var f *Frame
	for delivery := range sub.Subscription.Deliveries() {
		if delivery.Kind == DeliveryReplacePage {
			f = delivery.Records[0].Frame
		}
	}
	if f == nil || f.Text != receipt || !f.Closed || f.Preview {
		t.Fatalf("wrong completion %+v", f)
	}
	if directory.revision(entry.Session.SessionID) != 0 {
		t.Fatal("leaked directory watcher")
	}
}

func TestCommandPreviewConcurrentBurst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	spool := newTaskStreamTestSpool(t)
	r := NewRecorder(spool, nil)
	defer r.Close(context.Background())
	store := newTaskStreamTestStore()
	s := newTaskStreamTestService(t, store, spool, r)
	const streams = 8
	const chunks = 4096
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range streams {
		id := fmt.Sprintf("task-%d", i)
		entry := taskStreamTestEntry("session-1", id, task.KindCommand)
		entry.State = task.StateRunning
		entry.Running = true
		if err := store.Upsert(ctx, entry); err != nil {
			t.Fatal(err)
		}
		o := r.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: id, Kind: task.KindCommand, TerminalID: id, StartsAtTaskOrigin: true})
		subscribe := func() Subscription {
			result, err := s.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: id, Preview: true})
			if err != nil {
				t.Fatal(err)
			}
			return result.Subscription
		}
		slow, abandoned := subscribe(), subscribe()
		wg.Go(func() {
			defer slow.Close()
			<-start
			for j := range chunks {
				if err := o.ObserveTaskOutput(ctx, task.OutputEvent{Text: "stale\r\x1b[32m" + strconv.Itoa(j) + "\x1b[0m\n", Running: true}); err != nil {
					t.Error(err)
					return
				}
				if j == 100 {
					if err := abandoned.Close(); err != nil {
						t.Error(err)
						return
					}
					for range abandoned.Deliveries() {
					}
				}
			}
			exit := 17
			if err := o.ObserveTaskOutput(ctx, task.OutputEvent{Closed: true, State: "failed", ExitCode: &exit}); err != nil {
				t.Error(err)
				return
			}
			var last *Frame
			pages := 0
			for d := range slow.Deliveries() {
				if d.Kind == DeliveryReplacePage {
					last = d.Records[0].Frame
					pages++
				}
			}
			if pages > 2 || last == nil || !last.Closed || last.ExitCode == nil || *last.ExitCode != exit || last.Text != "4091\n4092\n4093\n4094\n4095\n" {
				t.Errorf("pages=%d last=%+v err=%v", pages, last, slow.Err())
			}
		})
	}
	close(start)
	wg.Wait()
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.writers) != 0 || r.queuedBytes.Load() != 0 {
		t.Fatalf("writers=%d queue=%d", len(r.writers), r.queuedBytes.Load())
	}
}

func TestCommandPreviewBrokenEscape(t *testing.T) {
	var p commandPreview
	p.appendText("a\xff\n\x1b]0;broken\nnext\n")
	if got := p.snapshot().Text; got != "a�\n\nnext\n" {
		t.Fatalf("%q", got)
	}

	p.appendText("\x1b]" + strings.Repeat("a", 4100) + "done")
	if !strings.HasSuffix(p.snapshot().Text, "done") {
		t.Fatal("unbounded escape")
	}
	var split commandPreview
	split.appendText("ok\xe4\xb8")
	if split.snapshot().Text != "ok" {
		t.Fatal("incomplete rune")
	}
	split.appendText("\xad\n")
	if split.snapshot().Text != "ok中\n" {
		t.Fatal("split UTF-8 lost")
	}
}
