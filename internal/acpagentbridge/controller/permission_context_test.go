package controller

import (
	"context"
	"testing"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
)

func TestControllerAndParticipantPermissionHandlersPreserveWorkDirAndLocations(t *testing.T) {
	t.Parallel()

	var line uint32 = 19
	req := testPermissionRequest("remote-1")
	req.ToolCall.Locations = []acpsdk.ToolCallLocation{{Path: "app/gatewayapp/guardian_prompt.go", Line: &line}}

	t.Run("controller_v1_uses_cfg_workdir_fallback_and_locations", func(t *testing.T) {
		requester := &recordingControllerApprovalRequester{}
		run := &controllerRun{
			remoteSessionID:   "remote-1",
			agent:             "agy",
			cwd:               "/workspace/session-repo",
			cfg:               subagent.AgentConfig{WorkDir: "/workspace/agent-worktree"},
			approvalRequester: requester,
		}
		if _, err := run.permissionHandler(context.Background(), req); err != nil {
			t.Fatalf("permissionHandler() error = %v", err)
		}
		if requester.last.WorkingDirectory != "/workspace/agent-worktree" {
			t.Fatalf("WorkingDirectory = %q, want %q", requester.last.WorkingDirectory, "/workspace/agent-worktree")
		}
		if len(requester.last.ToolCall.Locations) != 1 ||
			requester.last.ToolCall.Locations[0].Path != "app/gatewayapp/guardian_prompt.go" ||
			requester.last.ToolCall.Locations[0].Line == nil || *requester.last.ToolCall.Locations[0].Line != 19 {
			t.Fatalf("ToolCall.Locations = %#v, want preserved location", requester.last.ToolCall.Locations)
		}
	})

	t.Run("participant_v1_preserves_cwd_and_locations", func(t *testing.T) {
		requester := &recordingControllerApprovalRequester{}
		run := &participantRun{
			remoteSessionID:   "remote-1",
			agent:             "agy",
			cwd:               "/workspace/participant-repo",
			approvalRequester: requester,
		}
		if _, err := run.permissionHandler(context.Background(), req); err != nil {
			t.Fatalf("permissionHandler() error = %v", err)
		}
		if requester.last.WorkingDirectory != "/workspace/participant-repo" {
			t.Fatalf("WorkingDirectory = %q, want %q", requester.last.WorkingDirectory, "/workspace/participant-repo")
		}
		if len(requester.last.ToolCall.Locations) != 1 || requester.last.ToolCall.Locations[0].Path != "app/gatewayapp/guardian_prompt.go" {
			t.Fatalf("ToolCall.Locations = %#v, want preserved location", requester.last.ToolCall.Locations)
		}
	})

	t.Run("controller_and_participant_draft_v2_preserve_workdir", func(t *testing.T) {
		draftReq := v2.RequestPermissionRequest{
			SessionId: "remote-v2",
			Title:     "Run read-only search",
			Options:   []v2.PermissionOption{{OptionId: "allow_once", Name: "Allow once", Kind: "allow_once"}},
			Subject: &v2.RequestPermissionSubject{
				Command: &v2.RequestPermissionSubjectCommand{Type: "command", Command: "rg guardian app/", Cwd: "/workspace/session-repo"},
			},
		}

		ctrlRequester := &recordingControllerApprovalRequester{}
		ctrlRun := &controllerRun{
			remoteSessionID:   "remote-v2",
			agent:             "agy",
			cwd:               "/workspace/session-repo",
			approvalRequester: ctrlRequester,
		}
		if _, err := ctrlRun.draftPermissionHandler(context.Background(), draftReq); err != nil {
			t.Fatalf("controller draftPermissionHandler() error = %v", err)
		}
		if ctrlRequester.last.WorkingDirectory != "/workspace/session-repo" {
			t.Fatalf("controller draft WorkingDirectory = %q, want %q", ctrlRequester.last.WorkingDirectory, "/workspace/session-repo")
		}

		partRequester := &recordingControllerApprovalRequester{}
		partRun := &participantRun{
			remoteSessionID:   "remote-v2",
			agent:             "agy",
			cwd:               "/workspace/participant-repo",
			approvalRequester: partRequester,
		}
		if _, err := partRun.draftPermissionHandler(context.Background(), draftReq); err != nil {
			t.Fatalf("participant draftPermissionHandler() error = %v", err)
		}
		if partRequester.last.WorkingDirectory != "/workspace/participant-repo" {
			t.Fatalf("participant draft WorkingDirectory = %q, want %q", partRequester.last.WorkingDirectory, "/workspace/participant-repo")
		}
	})

	// Keep unused client import guarded by explicit type check.
	_ = client.RequestPermissionRequest{}
	_ = controller.ApprovalRequest{}
}
