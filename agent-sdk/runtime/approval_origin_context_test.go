package runtime

import (
	"context"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestExternalACPAndSubagentApprovalOriginPreservesWorkingDirectory(t *testing.T) {
	t.Parallel()

	sessionCWD := "/workspace/repo-474"
	active := session.Session{
		SessionRef: session.SessionRef{SessionID: "parent-session"},
		CWD:        sessionCWD,
	}

	t.Run("external_acp_main_inherits_session_cwd", func(t *testing.T) {
		var captured approval.Request
		bridge := controllerApprovalRequester{
			sessionRef: active.SessionRef,
			session:    active,
			requester: approvalRequesterFunc(func(_ context.Context, req approval.Request) (approval.Response, error) {
				captured = req
				return approval.Response{Outcome: "selected", OptionID: "allow_once", Approved: true}, nil
			}),
		}
		_, err := bridge.RequestControllerApproval(t.Context(), controller.ApprovalRequest{
			EndpointSessionID: "agy-remote-1",
			Agent:             "agy",
			ToolCall: session.ProtocolToolCall{
				ID:       "call-rg",
				Name:     "RunCommand",
				Kind:     "execute",
				RawInput: map[string]any{"command": "rg guardian_prompt app/gatewayapp"},
			},
			Options: []controller.ApprovalOption{
				{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		})
		if err != nil {
			t.Fatalf("RequestControllerApproval() error = %v", err)
		}
		if captured.Origin == nil || captured.Origin.WorkingDirectory != sessionCWD {
			t.Fatalf("external ACP main origin.WorkingDirectory = %#v, want %q", captured.Origin, sessionCWD)
		}
	})

	t.Run("external_acp_participant_inherits_session_cwd", func(t *testing.T) {
		var captured approval.Request
		bridge := controllerApprovalRequester{
			sessionRef:           active.SessionRef,
			session:              active,
			participantID:        "agy-participant-1",
			participantKind:      string(session.ParticipantKindACP),
			participantSessionID: "agy-part-sess",
			requester: approvalRequesterFunc(func(_ context.Context, req approval.Request) (approval.Response, error) {
				captured = req
				return approval.Response{Outcome: "selected", OptionID: "allow_once", Approved: true}, nil
			}),
		}
		_, err := bridge.RequestControllerApproval(t.Context(), controller.ApprovalRequest{
			EndpointSessionID: "agy-part-sess",
			Agent:             "agy",
			ToolCall: session.ProtocolToolCall{
				ID:       "call-git-grep",
				Name:     "RunCommand",
				Kind:     "execute",
				RawInput: map[string]any{"command": "git ls-files && git grep guardianPolicyCore"},
			},
			Options: []controller.ApprovalOption{
				{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		})
		if err != nil {
			t.Fatalf("RequestControllerApproval() error = %v", err)
		}
		if captured.Origin == nil || captured.Origin.Role != approval.RoleParticipant || captured.Origin.WorkingDirectory != sessionCWD {
			t.Fatalf("external ACP participant origin = %#v, want role=participant cwd=%q", captured.Origin, sessionCWD)
		}
	})

	t.Run("subagent_falls_back_to_session_cwd_and_keeps_explicit_child_cwd", func(t *testing.T) {
		var captured approval.Request
		bridge := subagentApprovalRequester{
			sessionRef: active.SessionRef,
			session:    active,
			requester: approvalRequesterFunc(func(_ context.Context, req approval.Request) (approval.Response, error) {
				captured = req
				return approval.Response{Outcome: "selected", OptionID: "allow_once", Approved: true}, nil
			}),
		}
		_, err := bridge.RequestSubagentApproval(t.Context(), approval.SubagentRequest{
			Origin:       approval.Origin{Endpoint: approval.EndpointExternalACP, SessionID: "child-1"},
			TaskID:       "task-474",
			ParentCallID: "spawn-474",
			Agent:        "agy",
			ToolCall:     session.ProtocolToolCall{ID: "call-1", Name: "RunCommand"},
			Options: []approval.Option{
				{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		})
		if err != nil {
			t.Fatalf("RequestSubagentApproval(fallback) error = %v", err)
		}
		if captured.Origin == nil || captured.Origin.WorkingDirectory != sessionCWD {
			t.Fatalf("subagent fallback origin.WorkingDirectory = %#v, want %q", captured.Origin, sessionCWD)
		}

		explicitChildCWD := "/workspace/worktree-child"
		_, err = bridge.RequestSubagentApproval(t.Context(), approval.SubagentRequest{
			Origin:       approval.Origin{Endpoint: approval.EndpointExternalACP, SessionID: "child-2", WorkingDirectory: explicitChildCWD},
			TaskID:       "task-474-b",
			ParentCallID: "spawn-474-b",
			Agent:        "agy",
			ToolCall:     session.ProtocolToolCall{ID: "call-2", Name: "RunCommand"},
			Options: []approval.Option{
				{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		})
		if err != nil {
			t.Fatalf("RequestSubagentApproval(explicit) error = %v", err)
		}
		if captured.Origin == nil || captured.Origin.WorkingDirectory != explicitChildCWD {
			t.Fatalf("subagent explicit origin.WorkingDirectory = %#v, want %q", captured.Origin, explicitChildCWD)
		}
	})
}
