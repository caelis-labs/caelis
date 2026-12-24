package taskstream

import (
	"context"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/streamspool"
)

func TestRecorderIdleTailBecomesVisibleWithinFlushWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	spool := newTaskStreamTestSpool(t)
	recorder := NewRecorder(spool, nil)
	defer recorder.Close(context.Background())
	observer := recorder.BindTaskOutput(ctx, task.OutputBinding{SessionID: "s", TaskID: "t", Kind: task.KindSubagent, StartsAtTaskOrigin: true})
	key, _, err := spool.Resolve(ctx, streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("s", "t")})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := spool.Reader(ctx, key, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	start := time.Now()
	if err := observer.ObserveTaskOutput(ctx, task.OutputEvent{Text: "one delta", Running: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Next(ctx); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 250*time.Millisecond {
		t.Fatalf("tail stalled: %s", elapsed)
	}
	t.Logf("single idle-tail event visible after %s (flush window %s)", elapsed, taskOutputFlushInterval)
}

func TestRecorderUnencodableOutputInvalidatesCache(t *testing.T) {
	spool := newTaskStreamTestSpool(t)
	recorder := NewRecorder(spool, nil)
	defer recorder.Close(context.Background())
	observer := recorder.BindTaskOutput(t.Context(), task.OutputBinding{SessionID: "s", TaskID: "t", Kind: task.KindSubagent, StartsAtTaskOrigin: true})
	err := observer.ObserveTaskOutput(t.Context(), task.OutputEvent{Event: &session.Event{Meta: map[string]any{"invalid": make(chan int)}}})
	if err == nil {
		t.Fatal("unsupported output was silently accepted")
	}
	if err := recorder.Flush(t.Context(), task.Ref{SessionID: "s", TaskID: "t"}); err == nil {
		t.Fatal("cache with a missing record remained complete")
	}
}
