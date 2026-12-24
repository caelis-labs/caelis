package subagent

import (
	"context"
	"testing"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
)

func TestSubagentPermissionOriginsPreserveWorkingDirectory(t *testing.T) {
	t.Parallel()

	t.Run("v1_translate_inherits_spawn_and_config_workdir", func(t *testing.T) {
		kind := acpsdk.ToolKindExecute
		title := "rg guardian_prompt app/gatewayapp"
		req := client.RequestPermissionRequest{
			SessionId: "child-v1",
			ToolCall: acpsdk.ToolCallUpdate{
				ToolCallId: "call-1",
				Kind:       &kind,
				Title:      &title,
				RawInput:   map[string]any{"command": "rg guardian_prompt app/gatewayapp"},
			},
			Options: []acpsdk.PermissionOption{
				{OptionId: "allow_once", Name: "Allow once", Kind: acpsdk.PermissionOptionKindAllowOnce},
				{OptionId: "reject_once", Name: "Reject", Kind: acpsdk.PermissionOptionKindRejectOnce},
			},
		}
		spawn := taskapi.SpawnContext{
			SessionRef:   session.SessionRef{SessionID: "parent-1"},
			CWD:          "/workspace/parent-repo",
			TaskID:       "task-1",
			ParentCallID: "spawn-1",
		}
		translated, err := translateApprovalRequest(spawn, AgentConfig{Name: "agy"}, "agy-001", req)
		if err != nil {
			t.Fatalf("translateApprovalRequest() error = %v", err)
		}
		if translated.Origin.WorkingDirectory != "/workspace/parent-repo" {
			t.Fatalf("v1 subagent origin.WorkingDirectory = %q, want %q", translated.Origin.WorkingDirectory, "/workspace/parent-repo")
		}
		withOverride, err := translateApprovalRequest(spawn, AgentConfig{Name: "agy", WorkDir: "/workspace/child-worktree"}, "agy-001", req)
		if err != nil {
			t.Fatalf("translateApprovalRequest(override) error = %v", err)
		}
		if withOverride.Origin.WorkingDirectory != "/workspace/child-worktree" {
			t.Fatalf("v1 subagent override origin.WorkingDirectory = %q, want %q", withOverride.Origin.WorkingDirectory, "/workspace/child-worktree")
		}
	})

	t.Run("v2_draft_inherits_spawn_and_config_workdir", func(t *testing.T) {
		var observed approval.SubagentRequest
		spawn := taskapi.SpawnContext{
			SessionRef:   session.SessionRef{SessionID: "parent-2"},
			CWD:          "/workspace/parent-repo",
			TaskID:       "task-2",
			ParentCallID: "spawn-2",
			ApprovalRequester: subagentApprovalRequesterFunc(func(_ context.Context, req approval.SubagentRequest) (approval.Response, error) {
				observed = req
				return approval.Response{Outcome: "selected", OptionID: "allow_once", Approved: true}, nil
			}),
		}
		run := &childRun{anchor: taskapi.Anchor{SessionID: "child-v2"}}
		req := v2.RequestPermissionRequest{
			SessionId: "child-v2",
			Title:     "Run read-only command",
			Options:   []v2.PermissionOption{{OptionId: "allow_once", Name: "Allow once", Kind: "allow_once"}},
			Subject: &v2.RequestPermissionSubject{
				Command: &v2.RequestPermissionSubjectCommand{Type: "command", Command: "git ls-files && git grep guardian", Cwd: "/workspace/parent-repo"},
			},
		}
		if _, err := (&Runner{}).boundDraftPermissionHandler(run, spawn, AgentConfig{Name: "agy"}, "agy-001")(t.Context(), req); err != nil {
			t.Fatalf("boundDraftPermissionHandler() error = %v", err)
		}
		if observed.Origin.WorkingDirectory != "/workspace/parent-repo" {
			t.Fatalf("v2 draft subagent origin.WorkingDirectory = %q, want %q", observed.Origin.WorkingDirectory, "/workspace/parent-repo")
		}
	})
}
