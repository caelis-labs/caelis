package taskstream

import (
	"context"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
)

type committedFixture struct {
	spoolReplayFixture
	owner     string
	workspace string
}

func (f *committedFixture) EventCheckpoint(_ context.Context, ref session.SessionRef) (session.EventCheckpoint, error) {
	if f.workspace != "" {
		ref.WorkspaceKey = f.workspace
	}
	return session.EventCheckpoint{ThroughSeq: 1, Session: session.Session{SessionRef: ref, Metadata: map[string]any{sessionvisibility.MetadataSystemManagedAgent: "subagent", sessionvisibility.MetadataSystemManagedParent: "session-1", sessionvisibility.MetadataSystemManagedTask: f.owner}}}, nil
}
func (f *committedFixture) EventsPage(_ context.Context, req session.EventPageRequest) (session.EventPage, error) {
	m := model.NewTextMessage(model.RoleAssistant, "local answer")
	return session.EventPage{NextSeq: 1, Events: []*session.Event{{Type: session.EventTypeAssistant, Message: &m, Scope: &session.EventScope{TurnID: "local"}}}}, nil
}
func TestChildCommittedHistoryOwnership(t *testing.T) {
	for _, owner := range []string{"task-1", "other", "parent-workspace", "child-workspace"} {
		t.Run(owner, func(t *testing.T) {
			e := restoredTaskFixture()
			e.Spec["target"] = task.Target{Selector: "helper", Placement: placement.Placement{Kind: placement.KindModel, Model: "fixture"}}
			f := &committedFixture{owner: owner}
			if owner == "parent-workspace" {
				f.owner = "task-1"
				e.Session.WorkspaceKey = "different"
			}
			if owner == "child-workspace" {
				f.owner = "task-1"
				f.workspace = "different"
			}
			spool := newTaskStreamTestSpool(t)
			r := NewRecorder(spool, nil)
			defer r.Close(context.Background())
			svc, err := New(Config{Tasks: newTaskStreamTestStore(e), Spool: spool, Recorder: r, Sessions: f, SubagentHistory: f, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret})
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.Events(t.Context(), Principal{ID: "owner"}, ReadRequest{SessionID: "session-1", TaskID: "task-1"})
			if f.loads.Load() != 0 {
				t.Fatal("unexpected provider load")
			}
			if owner != "task-1" {
				if err == nil {
					t.Fatal("cross-task read")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Deliveries) != 1 || len(result.Deliveries[0].Records) != 1 || session.EventText(result.Deliveries[0].Records[0].Frame.Event) != "local answer" {
				t.Fatalf("unexpected history %+v", result)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sub, err := svc.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Follow: true})
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Subscription.Close()
			for range sub.Subscription.Deliveries() {
			}
			if ctx.Err() != nil || sub.Subscription.Err() != nil {
				t.Fatal("terminal Follow did not finish", ctx.Err(), sub.Subscription.Err())
			}
		})
	}
}

type attachedFixture struct{ committedFixture }

func (*attachedFixture) LoadSession(context.Context, session.LoadSessionRequest) (session.LoadedSession, error) {
	return session.LoadedSession{Session: session.Session{SessionRef: session.SessionRef{SessionID: "session-1"}, Participants: []session.ParticipantBinding{{Kind: session.ParticipantKindSubagent, SessionID: "child", DelegationID: "task-1"}}}}, nil
}
func TestAttachedLocalTimelineLeases(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e := restoredTaskFixture()
	e.Spec["target"] = task.Target{Selector: "helper", Placement: placement.Placement{Kind: placement.KindModel, Model: "fixture"}}
	f := &attachedFixture{}
	f.owner = "task-1"
	spool := newTaskStreamTestSpool(t)
	r := NewRecorder(spool, nil)
	defer r.Close(ctx)
	released := make(chan struct{}, 4)
	svc, err := New(Config{Tasks: newTaskStreamTestStore(e), Spool: spool, Recorder: r, Sessions: f, SubagentHistory: f, Authorizer: taskStreamTestAuthorizer{}, Secret: taskStreamTestSecret, RetainObservation: func(session.SessionRef) (func(), error) { return func() { released <- struct{}{} }, nil }})
	if err != nil {
		t.Fatal(err)
	}
	open := func() Subscription {
		result, err := svc.Subscribe(ctx, Principal{ID: "owner"}, SubscribeRequest{SessionID: "session-1", TaskID: "task-1", Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		if d := nextTaskDelivery(t, ctx, result.Subscription); d.Kind != DeliveryAppendPage || len(d.Records) != 1 {
			t.Fatal(d)
		}
		return result.Subscription
	}
	stop := func(sub Subscription, want int) {
		if err := sub.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-released:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.writers) != want || len(r.followers) != want {
			t.Fatal("lease mismatch", len(r.writers), len(r.followers))
		}
	}
	first, second := open(), open()
	stop(first, 1)
	stop(second, 0)
	stop(open(), 0)
	if f.loads.Load() != 0 {
		t.Fatal("unexpected provider load")
	}
}
