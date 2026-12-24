package taskstream

import (
	"bytes"
	"context"
	"encoding/binary"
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
	for i, text := range []string{"visible response", "Authorization: Bearer fixture-secret"} {
		msg := model.NewTextMessage(model.RoleAssistant, text)
		if err := o.ObserveTaskOutput(t.Context(), task.OutputEvent{Event: &session.Event{Type: session.EventTypeAssistant, Message: &msg, Scope: &session.EventScope{TurnID: []string{"safe", "sensitive"}[i]}, Meta: map[string]any{"credential": "fixture-secret"}}}); err != nil {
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
	for path, mode := range map[string]os.FileMode{name: 0600, dir: 0700} {
		if err := os.Chmod(path, mode|0044); err != nil {
			t.Fatal(err)
		}
		if len(c.read(entry)) != 0 {
			t.Fatal("insecure permissions accepted")
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, age := range []time.Duration{-25 * time.Hour, time.Hour} {
		plain := binary.BigEndian.AppendUint64(nil, uint64(time.Now().Add(age).Unix()))
		data := c.box.Seal(nil, nil, append(plain, []byte(`[{"Turn":1,"Text":"sample"}]`)...), snapshotIdentity(entry))
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
		if len(c.read(entry)) != 0 {
			t.Fatal("invalid authenticated timestamp accepted", age)
		}
	}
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

func TestCachedDisplayIsPartialOnEveryHistoryWindow(t *testing.T) {
	entry := restoredTaskFixture()
	tasks := newTaskStreamTestStore(entry)
	spool := newTaskStreamTestSpool(t)
	r := NewRecorder(spool, nil)
	defer r.Close(context.Background())
	if err := r.EnableChildSnapshots(filepath.Join(t.TempDir(), "cache"), tasks, taskStreamTestSecret); err != nil {
		t.Fatal(err)
	}
	r.snapshots.write(snapshotWrite{partition: &recordingPartition{taskID: "task-1", sessionID: "session-1"}, activity: "a", payload: []byte(`[{"Turn":1,"Text":"first"},{"Turn":2,"Text":"second"},{"Turn":3,"Text":"third"}]`)})
	f := &spoolReplayFixture{}
	s, err := New(Config{Tasks: tasks, Recorder: r, Spool: spool, Sessions: f, SubagentHistory: f, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Events(t.Context(), Principal{ID: "owner"}, ReadRequest{SessionID: "session-1", TaskID: "task-1"})
	if err != nil || len(res.Deliveries) < 3 || res.Deliveries[0].Source != SourceReplacement || !res.Deliveries[1].PartialHistory {
		t.Fatalf("partial history presented as exact: %v %+v", err, res.Deliveries)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	sub, err := s.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", HistorySnapshot: true, HistoryTurns: 1, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Subscription.Close()
	var before string
	var marked bool
	for d := range sub.Subscription.Deliveries() {
		if d.Kind == DeliveryReplaceEnd {
			before = d.HistoryBefore
		}
		if d.Kind == DeliveryReplacePage {
			marked = d.PartialHistory && len(d.Records) == 1 && session.EventText(d.Records[0].Frame.Event) == "third"
		}
	}
	if ctx.Err() != nil || before == "" || !marked || sub.Subscription.Err() != nil || f.loads.Load() != 0 {
		t.Fatal("missing partial page", sub.Subscription.Err())
	}
	older, err := s.Subscribe(t.Context(), Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", HistorySnapshot: true, HistoryBefore: before, HistoryTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer older.Subscription.Close()
	pages := 0
	for d := range older.Subscription.Deliveries() {
		if d.PartialHistory {
			t.Fatal("repeated partial notice")
		}
		if d.Kind == DeliveryReplacePage {
			pages++
		}
	}
	if older.Subscription.Err() != nil || pages != 1 {
		t.Fatal(pages, older.Subscription.Err())
	}

}

func TestDisplayFilterSplitCredentials(t *testing.T) {
	var events []*session.Event
	for _, text := range []string{"authori", "zation: Bea", "rer abc", "def", "cookie: abc", "x-api-key: abc", "sk-test-key", "密码：示例"} {
		m := model.NewTextMessage(model.RoleAssistant, text)
		events = append(events, &session.Event{Type: session.EventTypeAssistant, Message: &m, Scope: &session.EventScope{TurnID: "turn"}})
	}
	if lines := displayLines(events); len(lines) > 0 {
		t.Fatalf("persisted %d credential fragments", len(lines))
	}
}

type delayedDisplayStore struct {
	task.Store
	entered, release chan struct{}
}

func (s delayedDisplayStore) Get(ctx context.Context, id string) (*task.Entry, error) {
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return s.Store.Get(ctx, id)
	}
}

func TestSlowCheckpointDoesNotBlockOtherReaders(t *testing.T) {
	entry := restoredTaskFixture()
	store := delayedDisplayStore{newTaskStreamTestStore(entry), make(chan struct{}), make(chan struct{})}
	r := NewRecorder(newTaskStreamTestSpool(t), nil)
	defer r.Close(t.Context())

	if err := r.EnableChildSnapshots(filepath.Join(t.TempDir(), "cache"), store, taskStreamTestSecret); err != nil {
		t.Fatal(err)
	}
	p := &recordingPartition{sessionID: "session-1", taskID: "task-1"}
	var w retainedChildOutput
	m := model.NewTextMessage(model.RoleAssistant, "answer")
	w.append(recordedTaskOutput{ActivityID: "a", Event: task.OutputEvent{Event: &session.Event{Type: session.EventTypeAssistant, Message: &m}}})
	r.checkpoint(p, &w)
	<-store.entered
	for range 100 {
		r.checkpoint(p, &w)
	}
	r.snapshots.queueMu.Lock()
	n := len(r.snapshots.queue)
	r.snapshots.queueMu.Unlock()
	if n != 1 {
		t.Fatalf("queued %d", n)
	}
	done := make(chan struct{})
	go func() { r.snapshots.read(entry); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader blocked by optional writer")
	}
	r.snapshots.forget(p.sessionID, p.taskID)
	close(store.release)
	if err := r.snapshots.close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(r.snapshots.dir); err != nil || len(files) != 0 {
		t.Fatal("detached checkpoint reappeared", err)
	}
}

func TestCancelledCloseStopsCheckpoint(t *testing.T) {
	store := delayedDisplayStore{newTaskStreamTestStore(restoredTaskFixture()), make(chan struct{}), make(chan struct{})}
	r := NewRecorder(newTaskStreamTestSpool(t), nil)
	if err := r.EnableChildSnapshots(filepath.Join(t.TempDir(), "cache"), store, taskStreamTestSecret); err != nil {
		t.Fatal(err)
	}
	defer close(store.release)
	var w retainedChildOutput
	m := model.NewTextMessage(model.RoleAssistant, "answer")
	w.append(recordedTaskOutput{ActivityID: "a", Event: task.OutputEvent{Event: &session.Event{Type: session.EventTypeAssistant, Message: &m}}})
	r.checkpoint(&recordingPartition{sessionID: "session-1", taskID: "task-1"}, &w)
	<-store.entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-r.snapshots.done:
	case <-time.After(time.Second):
		t.Fatal("checkpoint did not observe cancellation")
	}
	if files, err := os.ReadDir(r.snapshots.dir); err != nil || len(files) != 0 {
		t.Fatal("cancelled checkpoint published", err)
	}
}

func TestDisplayOrdinaryPaths(t *testing.T) {
	for text, want := range map[string]bool{
		"control/taskstream/subagent_history.go": true, "TestChildCommittedHistoryOwnership": true, "ordinary_function_identifier": true,
		"Authorization: Bearer example": false, "ghp_fixturevalue": false, "sk-example": false, "api_key=abc": false, "aF35dkjf0981dflkjws94kj": false, "token_value=abc": false, "tokenABC123": false, "/path/to/aF35dkjf0981dflkjws94kj": false,
	} {
		m := model.NewTextMessage(model.RoleAssistant, text)
		got := displayLines([]*session.Event{{Type: session.EventTypeAssistant, Message: &m}})
		if (len(got) > 0) != want {
			t.Error(text)
		}
	}
}
