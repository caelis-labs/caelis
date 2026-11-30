package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acptest/draftpeer"
)

func TestDraftChildAcceptedReceiptFailureQuarantinesOriginalTaskAndApproval(t *testing.T) {
	for _, failure := range []string{"missing-echo", "idle-wait-timeout"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			peer := &draftpeer.Peer{SessionID: "child-remote"}
			approvals := make(chan approval.SubagentRequest, 1)
			peer.OnPrompt = func(ctx context.Context, req v2.PromptRequest, activity, message string) (v2.PromptResponse, error) {
				second := peer.Prompts.Load() == 2
				if second {
					permission, err := peer.Permission(ctx, req.SessionId)
					if err != nil {
						return v2.PromptResponse{}, err
					}
					if permission.Outcome.Selected == nil || permission.Outcome.Selected.OptionId != "native-allow" {
						return v2.PromptResponse{}, fmt.Errorf("original native resolve lost: %+v", permission)
					}
				}
				if err := peer.State(ctx, req.SessionId, activity, "running", ""); err != nil {
					return v2.PromptResponse{}, err
				}
				if !second || failure != "missing-echo" {
					if err := peer.Echo(ctx, req.SessionId, message, "accepted input"); err != nil {
						return v2.PromptResponse{}, err
					}
				}
				if !second {
					if err := peer.State(ctx, req.SessionId, activity, "idle", "end_turn"); err != nil {
						return v2.PromptResponse{}, err
					}
				}
				return v2.PromptResponse{MessageId: v2.MessageId(message)}, nil
			}
			registry, err := NewRegistry([]AgentConfig{{Name: "helper", HostedAdapterID: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			runner, err := NewRunner(RunnerConfig{Registry: registry, EndpointResolver: peer})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runner.Quiesce(context.Background()) })
			events := make(chan childInputTestEvent, 64)
			spawn := childInputSpawnContext(t, "original-task", events)
			spawn.ParentCallID = "original-spawn-call"
			spawn.ApprovalRequester = subagentApprovalRequesterFunc(func(_ context.Context, req approval.SubagentRequest) (approval.Response, error) {
				approvals <- req
				return approval.Response{Outcome: "selected", OptionID: "native-allow", Approved: true}, nil
			})
			anchor, _, err := runner.Spawn(ctx, spawn, taskapi.DelegationRequest{Agent: "helper", Prompt: "initial input"})
			if err != nil {
				t.Fatal(err)
			}
			initial := waitChildActivityTerminalFor(t, ctx, events, spawn.ActivityID)
			if initial.Result == nil || initial.Result.State != taskapi.StateCompleted {
				t.Fatalf("initial activity failed: %+v", initial)
			}
			run, err := runner.lookup(anchor)
			if err != nil {
				t.Fatal(err)
			}
			// Spawn intentionally detaches caller deadlines. Install a bounded
			// producer context at its owning run, then use the public idle input path.
			producerCtx, cancelProducer := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancelProducer()
			run.mu.Lock()
			run.ctx = producerCtx
			run.cancel = cancelProducer
			run.mu.Unlock()
			started, expectedActivityID, err := submitChildInputTest(runner, events, ctx, agent.ChildInputRequest{Target: run.slot.target, Source: session.ActorRef{Kind: session.ActorKindController, ID: "original-controller"}, Input: "followup input"})
			if err != nil || !started.StartedActivity {
				t.Fatalf("idle input admission = %+v, %v", started, err)
			}
			terminal := waitChildActivityTerminalFor(t, ctx, events, expectedActivityID)
			if terminal.Result == nil || terminal.Result.State != taskapi.StateUnknownOutcome || terminal.Result.TaskID != anchor.TaskID || terminal.Result.Result != "" {
				t.Fatalf("receipt failure falsely settled or lost task: %+v", terminal)
			}
			var approval approval.SubagentRequest
			select {
			case approval = <-approvals:
			case <-ctx.Done():
				t.Fatal("original child approval owner lost")
			}
			if approval.TaskID != anchor.TaskID || approval.ParentCallID != spawn.ParentCallID || approval.Origin.SessionID != anchor.SessionID || approval.Origin.ParentSessionID != spawn.SessionRef.SessionID || approval.Approval == nil || approval.Approval.Context == nil || len(approval.Approval.Context.NativeRequestID) == 0 || approval.Approval.Subject == nil || approval.Approval.Subject.Kind != "command" || len(approval.Approval.Subject.Targets) != 2 || approval.Approval.Subject.Targets[0].Text != "git status" || len(approval.Approval.Options) != 2 || approval.Approval.Options[0].ID != "native-allow" {
				t.Fatalf("child approval owner/options/subject lost: %+v", approval)
			}
			retained, err := runner.lookup(anchor)
			if err != nil || retained != run {
				t.Fatalf("original task owner lost: %v", err)
			}
			run.mu.RLock()
			state, bound, remote := run.state, run.anchor, run.client
			run.mu.RUnlock()
			if state != taskapi.StateUnknownOutcome || bound != anchor || remote == nil {
				t.Fatalf("quarantine discarded owner: state=%s anchor=%+v client=%v", state, bound, remote != nil)
			}
			if !run.slot.activityCheckpoint().outputQuarantined {
				t.Fatal("unknown new activity retained live output admission")
			}
			runner.handleUpdate(run, client.UpdateEnvelope{SessionID: anchor.SessionID, Update: client.ContentChunk{SessionUpdate: client.UpdateAgentMessage, MessageID: "late-new-activity", Content: json.RawMessage(`{"type":"text","text":"late quarantined new activity"}`)}})
			for len(events) != 0 {
				late := <-events
				data, err := json.Marshal(late)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "late quarantined new activity") {
					t.Fatalf("late unknown activity output was admitted: %s", data)
				}
			}
			if peer.Prompts.Load() != 2 || peer.Opens.Load() != 1 {
				t.Fatalf("unknown followup was retried: prompts=%d opens=%d", peer.Prompts.Load(), peer.Opens.Load())
			}
		})
	}
}
