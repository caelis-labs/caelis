package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	sdkcontroller "github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/acptest/draftpeer"
)

type draftQuarantineApproval func(context.Context, sdkcontroller.ApprovalRequest) (sdkcontroller.ApprovalResponse, error)

func (f draftQuarantineApproval) RequestControllerApproval(ctx context.Context, req sdkcontroller.ApprovalRequest) (sdkcontroller.ApprovalResponse, error) {
	return f(ctx, req)
}

// The real Manager startup, reverse approval, prompt submission and completion
// paths consume an actual SDK peer. A receipt is never evidence of completion.
func TestDraftControllerAcceptedReceiptFailurePreservesUnknownAndApprovalOwner(t *testing.T) {
	for _, failure := range []string{"missing-echo", "idle-wait-timeout"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			approvals := make(chan sdkcontroller.ApprovalRequest, 1)
			peer := &draftpeer.Peer{SessionID: "controller-remote"}
			peer.OnPrompt = func(ctx context.Context, req v2.PromptRequest, activity, message string) (v2.PromptResponse, error) {
				response, err := peer.Permission(ctx, req.SessionId)
				if err != nil {
					return v2.PromptResponse{}, err
				}
				if response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "native-allow" {
					return v2.PromptResponse{}, fmt.Errorf("native option was replaced: %+v", response)
				}
				if err := peer.State(ctx, req.SessionId, activity, "running", ""); err != nil {
					return v2.PromptResponse{}, err
				}
				if failure != "missing-echo" {
					if err := peer.Echo(ctx, req.SessionId, message, "accepted input"); err != nil {
						return v2.PromptResponse{}, err
					}
				}
				return v2.PromptResponse{MessageId: v2.MessageId(message)}, nil
			}
			registry, err := subagent.NewRegistry([]subagent.AgentConfig{{Name: "helper", HostedAdapterID: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			manager, err := NewManager(Config{Registry: registry, EndpointResolver: peer})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = manager.Quiesce(context.Background()) })
			parent := session.Session{SessionRef: session.SessionRef{AppName: "caelis", UserID: "owner", SessionID: "parent", WorkspaceKey: "isolated"}, CWD: t.TempDir()}
			binding, err := manager.Activate(ctx, sdkcontroller.HandoffRequest{Session: parent, Agent: "helper", Source: "draft-quarantine-test"})
			if err != nil {
				t.Fatal(err)
			}
			requester := draftQuarantineApproval(func(_ context.Context, req sdkcontroller.ApprovalRequest) (sdkcontroller.ApprovalResponse, error) {
				approvals <- req
				return sdkcontroller.ApprovalResponse{Outcome: "selected", OptionID: "native-allow", Approved: true}, nil
			})
			turnCtx, cancelTurn := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancelTurn()
			var admissions []string
			turn, err := manager.RunTurn(turnCtx, sdkcontroller.TurnRequest{
				Session: parent, SessionRef: parent.SessionRef, TurnID: "original-turn",
				ContentParts: []model.ContentPart{{Type: model.ContentPartText, Text: "original input"}}, ApprovalRequester: requester,
				PromptAdmission: &agent.ControllerPromptAdmission{Accepted: func(_ context.Context, turnID string) error {
					admissions = append(admissions, turnID)
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := turn.WaitCompletion(ctx); !errorcode.Is(err, errorcode.UnknownOutcome) {
				t.Fatalf("accepted receipt failure = %v, want unknown outcome", err)
			}
			if len(admissions) != 1 || admissions[0] != "original-turn" {
				t.Fatalf("uncertain settlement changed proven insertion: %v", admissions)
			}
			var approval sdkcontroller.ApprovalRequest
			select {
			case approval = <-approvals:
			case <-ctx.Done():
				t.Fatal("original approval owner was lost")
			}
			if approval.EndpointSessionID != peer.SessionID || approval.Approval == nil || approval.Approval.Context == nil || len(approval.Approval.Context.NativeRequestID) == 0 || approval.Approval.Subject == nil || approval.Approval.Subject.Kind != "command" || len(approval.Approval.Subject.Targets) != 2 || approval.Approval.Subject.Targets[0].Text != "git status" || len(approval.Approval.Options) != 2 || approval.Approval.Options[0].ID != "native-allow" {
				t.Fatalf("approval identity/options/subject lost: %+v", approval)
			}
			manager.mu.RLock()
			run := manager.controllers[parent.SessionID]
			manager.mu.RUnlock()
			if run == nil || run.binding.ControllerID != binding.ControllerID || run.remoteSessionID != peer.SessionID {
				t.Fatalf("unknown outcome lost original controller binding: %+v", run)
			}
			if peer.Prompts.Load() != 1 || peer.Opens.Load() != 1 {
				t.Fatalf("unknown receipt retried: prompts=%d opens=%d", peer.Prompts.Load(), peer.Opens.Load())
			}
		})
	}
}
