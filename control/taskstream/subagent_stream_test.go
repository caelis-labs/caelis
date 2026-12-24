package taskstream

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/streamspool"
)

type spoolReplayFixture struct {
	loads atomic.Int32
	err   error
}

func (*spoolReplayFixture) LoadSession(context.Context, session.LoadSessionRequest) (session.LoadedSession, error) {
	return session.LoadedSession{Session: session.Session{SessionRef: session.SessionRef{SessionID: "session-1"}}}, nil
}
func (f *spoolReplayFixture) LoadHistory(ctx context.Context, req task.HistoryRequest) (session.LoadedSession, error) {
	f.loads.Add(1)
	if f.err != nil {
		return session.LoadedSession{}, f.err
	}
	events := []*session.Event{
		{ID: "input-1", Type: session.EventTypeUser, Text: "first prompt", Actor: session.ActorRef{Kind: session.ActorKindUser}, Scope: &session.EventScope{TurnID: "child:1"}},
		{ID: "tool-1", Type: session.EventTypeToolCall, Text: "first tool", Scope: &session.EventScope{TurnID: "child:1"}},
		{ID: "answer-1", Type: session.EventTypeAssistant, Text: "first answer", Scope: &session.EventScope{TurnID: "child:1"}},
		{ID: "answer-2", Type: session.EventTypeAssistant, Text: "second answer", Scope: &session.EventScope{TurnID: "child:2"}},
	}
	for _, event := range events {
		message := model.NewTextMessage(model.RoleAssistant, event.Text)
		event.Message = &message
	}
	observer, ok := req.Reconnect.Spawn.Output.(task.HistoryObserver)
	if !ok {
		return session.LoadedSession{}, errors.New("missing replay observer")
	}
	if err := observer.ReplaceTaskHistory(ctx, events); err != nil {
		return session.LoadedSession{}, err
	}
	return session.LoadedSession{Events: events}, nil
}

func restoredTaskFixture() *task.Entry {
	entry := taskStreamTestEntry("session-1", "task-1", task.KindSubagent)
	entry.Metadata["child_activity_id"] = "a"
	entry.Metadata["session_id"] = "child"
	entry.Spec = map[string]any{"target": task.Target{Selector: "helper", Placement: placement.Placement{Kind: placement.KindAgent, Agent: "helper"}}}
	return entry
}

func nextTaskDelivery(t *testing.T, ctx context.Context, sub Subscription) Delivery {
	t.Helper()
	select {
	case delivery, ok := <-sub.Deliveries():
		if !ok {
			t.Fatalf("subscription closed: %v", sub.Err())
		}
		return delivery
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return Delivery{}
	}
}

func TestChildReplayAndLiveShareOneSpoolAcrossIdleAndReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entry, spool := restoredTaskFixture(), newTaskStreamTestSpool(t)
	recorder, history := NewRecorder(spool, nil), &spoolReplayFixture{}
	t.Cleanup(func() { _ = recorder.Close(context.Background()) })
	service, err := New(Config{Tasks: newTaskStreamTestStore(entry), Spool: spool, Recorder: recorder, Sessions: history, SubagentHistory: history, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
	if err != nil {
		t.Fatal(err)
	}
	var subscriptions []Subscription
	for range 2 {
		result, err := service.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		subscriptions = append(subscriptions, result.Subscription)
		defer result.Subscription.Close()
	}
	var cursors []string
	for _, sub := range subscriptions {
		var texts []string
		for {
			delivery := nextTaskDelivery(t, ctx, sub)
			for _, record := range delivery.Records {
				if record.Frame != nil && record.Frame.Event != nil {
					texts = append(texts, session.EventText(record.Frame.Event))
				}
			}
			if delivery.Kind == DeliveryAppendPage && delivery.NextCursor != "" {
				cursors = append(cursors, delivery.NextCursor)
				break
			}
		}
		if strings.Join(texts, "|") != "first prompt|first tool|first answer|second answer" {
			t.Fatalf("replay lost history: %q", texts)
		}
	}
	if history.loads.Load() != 1 {
		t.Fatalf("provider loads=%d, want shared one", history.loads.Load())
	}
	// The durable directory can still say completed. Actual producer output must
	// arrive without waiting for its next Task commit or for a Closed frame.
	second := recorder.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: "task-1", ActivityID: "b", Kind: task.KindSubagent})
	if err := second.ObserveTaskOutput(ctx, task.OutputEvent{Running: true, State: "running", Text: "live before completion"}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range subscriptions {
		delivery := nextTaskDelivery(t, ctx, sub)
		if delivery.Kind != DeliveryAppendPage || len(delivery.Records) != 1 || delivery.Records[0].Frame.Text != "live before completion" {
			t.Fatalf("not live: %#v", delivery)
		}
	}
	reopened, err := service.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Cursor: cursors[0], Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Subscription.Close()
	delivery := nextTaskDelivery(t, ctx, reopened.Subscription)
	if delivery.Kind != DeliveryAppendPage || len(delivery.Records) != 1 || delivery.Records[0].Frame.Text != "live before completion" {
		t.Fatalf("reopen duplicated replay: %#v", delivery)
	}
	if history.loads.Load() != 1 {
		t.Fatal("reopen reloaded provider instead of retained spool")
	}
	terminal := task.OutputEvent{Closed: true, State: "failed", StopReason: "max_tokens", Reason: "Token limit reached."}
	if err := second.ObserveTaskOutput(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	for _, sub := range append(subscriptions, reopened.Subscription) {
		delivery := nextTaskDelivery(t, ctx, sub)
		if len(delivery.Records) != 1 {
			t.Fatalf("terminal delivery=%+v", delivery)
		}
		f := delivery.Records[0].Frame
		if f == nil || !f.Closed || f.StopReason != terminal.StopReason || f.Reason != terminal.Reason || f.State != terminal.State {
			t.Fatalf("terminal frame=%+v", f)
		}
	}
}

func TestChildHistoryMissingReplayIdentityStopsBeforeProviderLoad(t *testing.T) {
	for _, missing := range []string{"session_id", "target"} {
		t.Run(missing, func(t *testing.T) {
			entry, spool := restoredTaskFixture(), newTaskStreamTestSpool(t)
			delete(entry.Metadata, missing)
			delete(entry.Spec, missing)
			recorder, history := NewRecorder(spool, nil), &spoolReplayFixture{}
			defer recorder.Close(context.Background())
			service, err := New(Config{Tasks: newTaskStreamTestStore(entry), Spool: spool, Recorder: recorder,
				Sessions: history, SubagentHistory: history, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := service.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{
				SessionID: entry.Session.SessionID, TaskID: entry.TaskID, Follow: true, HistorySnapshot: true, HistoryTurns: 16,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer result.Subscription.Close()
			if _, open := <-result.Subscription.Deliveries(); open || !errorcode.Is(result.Subscription.Err(), errorcode.FailedPrecondition) || history.loads.Load() != 0 {
				t.Fatalf("missing %s: delivery=%t, error=%v, provider loads=%d", missing, open, result.Subscription.Err(), history.loads.Load())
			}
		})
	}
}

func TestChildHistoryFailureNeverPublishesTaskFinalAsFullHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	entry, spool := restoredTaskFixture(), newTaskStreamTestSpool(t)
	entry.Result = map[string]any{"result": "only final answer"}
	recorder, history := NewRecorder(spool, nil), &spoolReplayFixture{err: errors.New("provider replay failed")}
	t.Cleanup(func() { _ = recorder.Close(context.Background()) })
	service, err := New(Config{Tasks: newTaskStreamTestStore(entry), Spool: spool, Recorder: recorder, Sessions: history, SubagentHistory: history, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Subscription.Close()
	select {
	case delivery, ok := <-result.Subscription.Deliveries():
		if ok {
			t.Fatalf("failed replay replaced document: %#v", delivery)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if result.Subscription.Err() == nil {
		t.Fatal("failure was hidden")
	}
}

type blockingReplayStore struct {
	streamspool.Store
	entered, release chan struct{}
}

func (s blockingReplayStore) Register(ctx context.Context, key streamspool.LogicalKey, opts streamspool.WriterOptions) (streamspool.Writer, error) {
	w, err := s.Store.Register(ctx, key, opts)
	if err == nil && opts.Unpublished {
		return &blockingReplayWriter{Writer: w, entered: s.entered, release: s.release}, nil
	}
	return w, err
}

type blockingReplayWriter struct {
	streamspool.Writer
	entered, release chan struct{}
	blocked          bool
}

func (w *blockingReplayWriter) AppendBatch(ctx context.Context, records []streamspool.Record) (streamspool.Offset, error) {
	if !w.blocked {
		w.blocked = true
		close(w.entered)
		<-w.release
	}
	return w.Writer.AppendBatch(ctx, records)
}

func TestReplayPublicationIsAtomicAndDoesNotBlockLiveProducer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	base := newTaskStreamTestSpool(t)
	blocked := blockingReplayStore{Store: base, entered: make(chan struct{}), release: make(chan struct{})}
	recorder := NewRecorder(blocked, nil)
	t.Cleanup(func() { _ = recorder.Close(context.Background()) })
	observer := recorder.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: "task-1", Kind: task.KindSubagent})
	logical := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("session-1", "task-1")}
	old, _, _ := base.Resolve(ctx, logical)
	if err := observer.(task.HistoryObserver).ReplaceTaskHistory(ctx, []*session.Event{{Type: session.EventTypeAssistant, Text: "old complete history"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer func() {
		select {
		case <-blocked.release:
		default:
			close(blocked.release)
		}
	}()
	produced := make(chan error, 1)
	go func() {
		for range 100 {
			if err := observer.ObserveTaskOutput(ctx, task.OutputEvent{Text: "live", Running: true}); err != nil {
				produced <- err
				return
			}
		}
		produced <- nil
	}()
	select {
	case err := <-produced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("disk blocked producer")
	}
	current, bounds, err := base.Resolve(ctx, logical)
	if err != nil || current != old || bounds.OriginComplete {
		t.Fatalf("partial replay published: %#v %v", bounds, err)
	}
	close(blocked.release)
	if err := recorder.Flush(ctx, task.Ref{SessionID: "session-1", TaskID: "task-1"}); err != nil {
		t.Fatal(err)
	}
	current, bounds, err = base.Resolve(ctx, logical)
	if err != nil || current == old || !bounds.OriginComplete || bounds.High != 101 {
		t.Fatalf("replay/live join=%#v %v", bounds, err)
	}
	reader, err := base.Reader(ctx, current, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for index := range 101 {
		record, err := reader.Next(ctx)
		if err != nil || record.Offset != streamspool.Offset(index) {
			t.Fatalf("ordered record %d: %#v %v", index, record, err)
		}
	}
}

func TestFailedChildCacheRebuildsFromProviderOnNewSubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	entry, spool := restoredTaskFixture(), newTaskStreamTestSpool(t)
	recorder, history := NewRecorder(spool, nil), &spoolReplayFixture{}
	defer recorder.Close(context.Background())
	observer := recorder.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: "task-1", Kind: task.KindSubagent, StartsAtTaskOrigin: true}).(*boundRecorder)
	if err := observer.ObserveTaskOutput(ctx, task.OutputEvent{Text: "incomplete"}); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(ctx, task.Ref{SessionID: "session-1", TaskID: "task-1"}); err != nil {
		t.Fatal(err)
	}
	if err := recorder.failQueue(observer.partition, streamspool.ErrLimit); !errors.Is(err, streamspool.ErrLimit) {
		t.Fatal(err)
	}
	select {
	case <-observer.partition.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	service, err := New(Config{Tasks: newTaskStreamTestStore(entry), Spool: spool, Recorder: recorder, Sessions: history, SubagentHistory: history, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Events(ctx, Principal{ID: "owner"}, ReadRequest{SessionID: "session-1", TaskID: "task-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Deliveries) != 1 || result.Deliveries[0].Kind != DeliveryAppendPage || len(result.Deliveries[0].Records) != 4 || history.loads.Load() != 1 {
		t.Fatalf("recovery = %#v", result)
	}
	if err := observer.ObserveTaskOutput(ctx, task.OutputEvent{Text: "stale writer"}); !errors.Is(err, streamspool.ErrLimit) {
		t.Fatalf("old producer redirected into recovered cache: %v", err)
	}
}

func TestRecoveredHistoryWriterOwnership(t *testing.T) {
	for _, mode := range []string{"failure", "borrowed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			e := restoredTaskFixture()
			f := &spoolReplayFixture{}
			f.err = errors.New("offline")
			spool := newTaskStreamTestSpool(t)
			r := NewRecorder(spool, nil)
			defer r.Close(ctx)
			if mode == "borrowed" {
				r.BindTaskOutput(ctx, task.OutputBinding{SessionID: "session-1", TaskID: "task-1", Kind: task.KindSubagent})
			}
			s := service{sessions: f, subagentHistory: f, recorder: r}
			_, err := s.loadProviderSubagentHistory(ctx, e, "child")
			if !errors.Is(err, f.err) {
				t.Fatal(err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if (len(r.writers) > 0) != (mode == "borrowed") {
				t.Fatal("wrong writer lifetime", len(r.writers))
			}
		})
	}
}

func TestHistoryCleanupRespectsLiveTakeover(t *testing.T) {
	ctx := t.Context()
	r := NewRecorder(newTaskStreamTestSpool(t), nil)
	defer r.Close(ctx)
	binding := task.OutputBinding{SessionID: "session-1", TaskID: "task-1", Kind: task.KindSubagent}
	history := r.bindOutput(ctx, binding, true)
	live := r.BindTaskOutput(ctx, binding)
	if err := r.finishHistory(ctx, history, true); err != nil {
		t.Fatal(err)
	}
	if err := live.ObserveTaskOutput(ctx, task.OutputEvent{Running: true, Text: "live"}); err != nil {
		t.Fatal(err)
	}
}
