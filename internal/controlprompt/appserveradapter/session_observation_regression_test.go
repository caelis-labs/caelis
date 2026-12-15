package appserveradapter

import (
	"context"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

type admissionContextClient struct {
	*sessionClientAdapterTestClient
	contexts chan context.Context
}

func (c *admissionContextClient) Prompt(ctx context.Context, req appserver.PromptRequest) (appserver.CommandResult, error) {
	c.contexts <- ctx
	return c.sessionClientAdapterTestClient.Prompt(ctx, req)
}

func TestSessionInterruptDoesNotCancelAnotherSessionsAdmission(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(map[bool]string{false: "resumed", true: "created"}[fresh], func(t *testing.T) {
			release := make(chan struct{})
			client := &admissionContextClient{
				sessionClientAdapterTestClient: &sessionClientAdapterTestClient{
					createSessionID: "b",
					target:          appserver.TurnTarget{HandleID: "h-b", RunID: "r-b", TurnID: "t-b"},
					subscription:    newSessionClientAdapterTestSubscription(), promptRelease: release,
				},
				contexts: make(chan context.Context, 1),
			}
			adapter := newSessionClientAdapterForTest(t, client.sessionClientAdapterTestClient, &sessionClientAdapterTestParticipantClient{}, "a", "cli-tui")
			var err error
			adapter.turns, err = appserver.NewSessionTurnClient(client)
			if err != nil {
				t.Fatal(err)
			}
			if fresh {
				if err := adapter.ResetSession(context.Background(), session.WorkspaceRef{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := adapter.ResumeSession(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = adapter.Close() })
			defer close(release)
			done := make(chan error, 1)
			go func() {
				_, err := adapter.Submit(context.Background(), controlprompt.Submission{Text: "B input"})
				done <- err
			}()
			var admissionCtx context.Context
			select {
			case admissionCtx = <-client.contexts:
			case <-time.After(time.Second):
				t.Fatal("B admission did not start")
			}
			if err := adapter.InterruptSession(context.Background(), "a"); err == nil {
				t.Error("old Session interrupt was accepted")
			}
			if err := admissionCtx.Err(); err != nil {
				t.Errorf("B admission context cancelled: %v", err)
			}
			adapter.activeMu.Lock()
			if len(adapter.admissions) != 1 {
				t.Error("B admission was removed")
			}
			for _, admission := range adapter.admissions {
				if admission.cancelled || admission.interrupted {
					t.Error("B admission marked cancelled or interrupted")
				}
			}
			adapter.activeMu.Unlock()
			if err := adapter.InterruptSession(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("current Session interrupt did not stop admission")
				}
			case <-time.After(time.Second):
				t.Fatal("current Session interrupt did not finish")
			}
		})
	}
}

func TestSessionObservationRefreshesEpochForLaterTurn(t *testing.T) {
	client := &sessionClientAdapterTestClient{
		subscription: newSessionClientAdapterTestSubscription(),
		state:        appserver.SessionState{SessionID: "s", Revision: 10, Controller: session.ControllerBinding{EpochID: "e1"}},
	}
	adapter := newSessionClientAdapterForTest(t, client, &sessionClientAdapterTestParticipantClient{}, "s", "cli-tui")
	snapshot, err := adapter.ResumeSession(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	r := snapshot.Reconnect.(*clientSessionReconnect)
	client.state.Revision = 20
	client.state.Controller.EpochID = "e2"
	client.state.Run = appserver.RunState{Active: true, HandleID: "h2", RunID: "r2", TurnID: "t2"}
	r.ObserveEvent(eventstream.Envelope{Kind: eventstream.KindLifecycle, SessionID: "s", HandleID: "h2", RunID: "r2", TurnID: "t2", Lifecycle: &eventstream.Lifecycle{State: eventstream.LifecycleStateRunning}})
	if err := r.SubmitApproval(context.Background(), controlprompt.ApprovalDecision{RequestID: "approval-2", Approved: true}); err != nil {
		t.Fatal(err)
	}
	stale := appserver.InputOperation{ID: "stale", ExpectedTarget: appserver.TurnTarget{HandleID: "h1", RunID: "r1", TurnID: "t1"}}
	if err := r.steer(t.Context(), stale, "stale input", "", nil); err == nil || client.steer.OperationID != "" {
		t.Fatal("delayed input steered a different Turn")
	}
	if err := r.steer(context.Background(), appserver.InputOperation{ID: "later-id", ExpectedTarget: adapter.RunningPromptTarget()}, "later input", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := adapter.InterruptSession(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if got := client.approval; got.Target != reconnectTarget(client.state) || got.ExpectedControllerEpoch != "" || got.ExpectedRevision != nil {
		t.Errorf("approval did not use the new Turn target: %#v", got)
	}
	if base := client.interrupt.WriteBase; base.ExpectedControllerEpoch != "e2" || base.ExpectedRevision == nil || *base.ExpectedRevision != 20 {
		t.Errorf("interrupt wrote stale controller state: %#v", base)
	}
	if steer := client.steer; steer.OperationID != "later-id" || steer.ExpectedControllerEpoch != "e2" || steer.ExpectedRevision != nil ||
		steer.Target != (appserver.TurnTarget{HandleID: "h2", RunID: "r2", TurnID: "t2"}) {
		t.Errorf("steer did not use the new Turn and controller fence: %#v", steer)
	}
	if r.State().Controller.EpochID != "e2" {
		t.Error("observer did not retain the new Turn controller")
	}
}

func TestSessionObservationRejectsUnmatchedControllerSnapshot(t *testing.T) {
	for _, change := range []string{"session", "handle", "run", "turn", "epoch", "observation"} {
		t.Run(change, func(t *testing.T) {
			state := appserver.SessionState{SessionID: "s", Controller: session.ControllerBinding{EpochID: "e2"}, Run: appserver.RunState{Active: true, HandleID: "h2", RunID: "r2", TurnID: "t2"}}
			client := &observationContextClient{sessionClientAdapterTestClient: &sessionClientAdapterTestClient{state: state}}
			r := &clientSessionReconnect{client: client, state: appserver.SessionState{SessionID: "s"}}
			env := eventstream.Envelope{Kind: eventstream.KindLifecycle, SessionID: "s", HandleID: "h2", RunID: "r2", TurnID: "t2", Lifecycle: &eventstream.Lifecycle{State: eventstream.LifecycleStateRunning}}
			r.ObserveEvent(env)
			switch change {
			case "session":
				client.state.SessionID = "other"
			case "handle":
				client.state.Run.HandleID = "other"
			case "run":
				client.state.Run.RunID = "other"
			case "turn":
				client.state.Run.TurnID = "other"
			case "epoch":
				client.state.Controller.EpochID = ""
			case "observation":
				client.inspectHook = func() { env.TurnID = "t3"; r.ObserveEvent(env) }
			}
			if err := r.steer(context.Background(), appserver.InputOperation{}, "stale input", "", nil); err == nil {
				t.Fatal("unmatched snapshot authorized input")
			}
			if client.steer.Target != (appserver.TurnTarget{}) {
				t.Fatal("unmatched snapshot reached Steer")
			}
			if r.State().Controller.EpochID != "" {
				t.Fatal("unmatched snapshot pinned controller")
			}
		})
	}
}

func TestSessionObservationKeepsPinnedEpochAfterHandoff(t *testing.T) {
	state := appserver.SessionState{SessionID: "s", Controller: session.ControllerBinding{EpochID: "e1"}, Run: appserver.RunState{Active: true, HandleID: "h1", RunID: "r1", TurnID: "t1"}}
	client := &sessionClientAdapterTestClient{state: state}
	r := &clientSessionReconnect{state: state, client: client}
	client.state.Controller.EpochID = "e2"
	if err := r.steer(context.Background(), appserver.InputOperation{}, "captured input", "", nil); err != nil {
		t.Fatal(err)
	}
	if client.steer.ExpectedControllerEpoch != "e1" || client.steer.Target != reconnectTarget(state) {
		t.Fatal("old input adopted latest authority")
	}
}

func TestIdleSessionReconnectResolvesBackgroundApprovalTarget(t *testing.T) {
	target := appserver.TurnTarget{HandleID: "child-h", RunID: "child-r", TurnID: "child-t"}
	client := &sessionClientAdapterTestClient{
		subscription: newSessionClientAdapterTestSubscription(),
		state: appserver.SessionState{SessionID: "s", Revision: 4, Controller: session.ControllerBinding{EpochID: "e"},
			Approval: appserver.ApprovalState{Active: &appserver.ActiveApproval{RequestID: "background-approval", Target: target,
				Scope: eventstream.ScopeSubagent, ScopeID: "child-task", Permission: &session.ProtocolApproval{
					ToolCall: session.ProtocolToolCall{ID: "write-1", Name: "Write"}, Options: []session.ProtocolApprovalOption{{ID: "allow", Name: "Allow once", Kind: "allow_once"}},
				},
			}},
		},
	}
	adapter := newSessionClientAdapterForTest(t, client, &sessionClientAdapterTestParticipantClient{}, "s", "cli-tui")
	snapshot, err := adapter.ResumeSession(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if err := snapshot.Reconnect.SubmitApproval(t.Context(), controlprompt.ApprovalDecision{RequestID: "background-approval", OptionID: "allow", Approved: true}); err != nil {
		t.Fatal(err)
	}
	if client.approval.Target != target {
		t.Fatalf("approval used foreground target: %#v", client.approval)
	}
}

func TestSessionObserverResolvesApprovalAfterControllerRehydration(t *testing.T) {
	target := appserver.TurnTarget{HandleID: "handle", RunID: "run", TurnID: "turn"}
	run := appserver.RunState{Active: true, HandleID: target.HandleID, RunID: target.RunID, TurnID: target.TurnID}
	client := &sessionClientAdapterTestClient{
		state: appserver.SessionState{SessionID: "s", Run: run, Revision: 5, Controller: session.ControllerBinding{EpochID: "rehydrated"},
			Approval: appserver.ApprovalState{Active: &appserver.ActiveApproval{RequestID: "permission", Target: target}}},
	}
	reconnect := &clientSessionReconnect{client: client,
		state: appserver.SessionState{SessionID: "s", Run: run, Revision: 4, Controller: session.ControllerBinding{EpochID: "before-admission"}}}
	if err := reconnect.SubmitApproval(t.Context(), controlprompt.ApprovalDecision{RequestID: "permission", Outcome: "selected", OptionID: "deny"}); err != nil {
		t.Fatal(err)
	}
	got := client.approval
	if got.Target != target || got.ApprovalRequestID != "permission" || got.OptionID != "deny" ||
		got.ExpectedControllerEpoch != "" || got.ExpectedRevision != nil {
		t.Fatalf("approval was not bound to the admitted request and Turn: %#v", got)
	}
}
