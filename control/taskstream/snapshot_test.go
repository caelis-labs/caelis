package taskstream

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
)

func TestExternalDisplayRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	entry := restoredTaskFixture()
	tasks := newTaskStreamTestStore(entry)
	provider := &spoolReplayFixture{err: errors.New("must not start ACP")}
	open := func() (*Recorder, Service) {
		spool := newTaskStreamTestSpool(t)
		r := NewRecorder(spool, nil)
		if err := r.EnableChildSnapshots(dir, tasks, taskStreamTestSecret); err != nil {
			t.Fatal(err)
		}
		s, err := New(Config{Tasks: tasks, Spool: spool, Recorder: r, Sessions: provider, SubagentHistory: provider, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
		if err != nil {
			t.Fatal(err)
		}
		return r, s
	}
	r, _ := open()
	o := r.BindTaskOutput(t.Context(), task.OutputBinding{SessionID: "session-1", TaskID: "task-1", ActivityID: "a", Kind: task.KindSubagent, StartsAtTaskOrigin: true})
	for _, text := range []string{"visible response", "Authorization: Bearer fixture-secret"} {
		msg := model.NewTextMessage(model.RoleAssistant, text)
		if err := o.ObserveTaskOutput(t.Context(), task.OutputEvent{Event: &session.Event{Type: session.EventTypeAssistant, Message: &msg, Meta: map[string]any{"credential": "fixture-secret"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.ObserveTaskOutput(t.Context(), task.OutputEvent{Closed: true, State: "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, snapshotPrefix("session-1", "task-1"))
	raw, err := os.ReadFile(name)
	if err != nil || bytes.Contains(raw, []byte("visible response")) {
		t.Fatal("expected encrypted display cache", err)
	}
	st, err := os.Stat(name)
	if err != nil || st.Mode().Perm()&0077 != 0 {
		t.Fatal("private file required", err)
	}
	fresh, svc := open()
	defer fresh.Close(context.Background())
	lines := fresh.snapshots.read(entry)
	if len(lines) != 1 || lines[0].Text != "visible response" {
		t.Fatal("unexpected cached fields")
	}
	bad := task.CloneEntry(entry)
	bad.Metadata["session_id"] = "another"
	if len(fresh.snapshots.read(bad)) != 0 {
		t.Fatal("foreign snapshot accepted")
	}
	result, err := svc.Events(t.Context(), Principal{ID: "owner"}, ReadRequest{SessionID: "session-1", TaskID: "task-1"})
	if err != nil || provider.loads.Load() != 0 {
		t.Fatal("cache did not avoid provider", err)
	}
	found := false
	for _, d := range result.Deliveries {
		for _, rec := range d.Records {
			if rec.Frame != nil && session.EventText(rec.Frame.Event) == "visible response" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("cached answer missing")
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(name, old, old); err != nil {
		t.Fatal(err)
	}
	if len(fresh.snapshots.read(entry)) != 0 {
		t.Fatal("expired snapshot accepted")
	}
	if err := fresh.ReleaseSession(t.Context(), entry.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("snapshot not removed")
	}
}

func TestUnsettledChildCannotLoad(t *testing.T) {
	for _, state := range []task.State{task.StateRunning, task.StateUnknownOutcome} {
		entry := restoredTaskFixture()
		entry.State = state
		entry.Running = state == task.StateRunning
		f := &spoolReplayFixture{}
		spool := newTaskStreamTestSpool(t)
		r := NewRecorder(spool, nil)
		svc, err := New(Config{Tasks: newTaskStreamTestStore(entry), Spool: spool, Recorder: r, Sessions: f, SubagentHistory: f, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.Events(t.Context(), Principal{ID: "owner"}, ReadRequest{SessionID: "session-1", TaskID: "task-1"})
		if err == nil || f.loads.Load() != 0 {
			t.Fatal("unsettled replay", state, err)
		}
		r.Close(t.Context())
	}
}

func TestDisplaySnapshotCapacityAndCorruption(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	entry := restoredTaskFixture()
	r := NewRecorder(newTaskStreamTestSpool(t), nil)
	defer r.Close(context.Background())
	if err := r.EnableChildSnapshots(dir, newTaskStreamTestStore(entry), taskStreamTestSecret); err != nil {
		t.Fatal(err)
	}
	c := r.snapshots
	for i := range 70 {
		name := snapshotPrefix("other", string(rune('A'+i)))
		if err := os.WriteFile(filepath.Join(dir, name), []byte("bad"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c.write(snapshotWrite{partition: &recordingPartition{taskID: "task-1", sessionID: "session-1"}, activity: "a", payload: []byte(`[{"Turn":1,"Text":"sample"}]`)})
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 64 || len(c.read(entry)) != 1 {
		t.Fatal(len(files), err)
	}
	name := filepath.Join(dir, snapshotPrefix("session-1", "task-1"))
	if err := os.WriteFile(name, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if len(c.read(entry)) != 0 {
		t.Fatal("corrupt snapshot accepted")
	}
	if err := r.ReleaseTask(t.Context(), task.Ref{SessionID: "session-1", TaskID: "task-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("detached snapshot retained")
	}
}
