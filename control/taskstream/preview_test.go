package taskstream

import (
	"context"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"testing"
	"time"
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
