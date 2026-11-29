package gatewayapp

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/argparse"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	"github.com/caelis-labs/caelis/internal/kernel"
)

const guardianCommandEvidenceTail = 96

type guardianCommandFailure struct {
	Sequence uint64 `json:"sequence"`
	CallID   string `json:"tool_call_id"`
	Error    string `json:"error"`
}

type guardianCommandTarget struct {
	command string
	workdir string
	tty     bool
}

// A current request can use one earlier prelaunch failure from its own turn.
// Read the durable tail because nested RunCommand receipts are mirrors. No
// command output or tool payload is added to the resident dialogue.
func guardianPriorCommandFailure(ctx context.Context, service session.Service, req kernel.ApprovalReviewRequest) *guardianCommandFailure {
	current := req.RuntimeRequest
	origin := current.Origin
	if origin == nil || origin.Role != approval.RoleMain || origin.Endpoint != approval.EndpointBuiltin || origin.SessionID != req.SessionRef.SessionID ||
		current.Execution.SessionID != req.SessionRef.SessionID || current.Execution.TurnID == "" || current.Execution.ItemID == "" ||
		current.Call.Name != shell.RunCommandToolName || current.Tool.Name != shell.RunCommandToolName || !filepath.IsAbs(origin.WorkingDirectory) ||
		len(current.Call.Input) > guardianMaxActionBytes {
		return nil
	}
	target, permission, ok := guardianCommandArgs(rawJSONMap(current.Call.Input), origin.WorkingDirectory)
	if !ok || permission != tool.CommandSandboxPermissionRequireEscalated {
		return nil
	}
	reader, paged := service.(session.PagedReader)
	checkpoints, checkpointed := service.(session.EventCheckpointReader)
	if !paged || !checkpointed {
		return nil
	}
	cut, err := checkpoints.EventCheckpoint(ctx, req.SessionRef)
	if err != nil || cut.ThroughSeq == 0 {
		return nil
	}
	start := max(cut.ThroughSeq, guardianCommandEvidenceTail) - guardianCommandEvidenceTail
	page, err := reader.EventsPage(ctx, session.EventPageRequest{
		SessionRef: req.SessionRef, AfterSeq: start, ThroughSeq: cut.ThroughSeq,
		Limit: guardianCommandEvidenceTail, Visibility: session.EventPageAllDurable,
	})
	if err != nil {
		return nil
	}
	for i, event := range page.Events {
		if event != nil && event.Tool != nil && event.Tool.Binding == nil && event.Tool.Execution == current.Execution &&
			event.Tool.ID == current.Call.ID && session.EventTypeOf(event) == session.EventTypeToolCall {
			return guardianLatestCommandFailure(page.Events[:i], current.Execution, target, origin.WorkingDirectory)
		}
	}
	return nil
}

func guardianLatestCommandFailure(events []*session.Event, current tool.InvocationContext, target guardianCommandTarget, cwd string) *guardianCommandFailure {
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event == nil || event.Tool == nil || event.Tool.Name != shell.RunCommandToolName || event.Tool.Binding != nil ||
			event.ChildOrigin != nil || (event.Scope != nil && event.Scope.Participant.ID != "") ||
			session.EventTypeOf(event) != session.EventTypeToolResult {
			continue
		}
		runtimeMirror := session.IsMirror(event) && event.Scope != nil && event.Scope.Source == "runtime_tool"
		if !session.IsCanonicalHistoryEvent(event) && !runtimeMirror {
			continue
		}
		occurrence := event.Tool.Execution
		if occurrence.SessionID != current.SessionID || occurrence.TurnID != current.TurnID || occurrence.ItemID == "" || occurrence == current {
			continue
		}
		previous, permission, ok := guardianCommandArgs(event.Tool.Input, cwd)
		if !ok || previous != target {
			continue
		}
		// The newest result for the same target controls the observation.
		// A success, running process, Host retry or untyped result supersedes older failures.
		if permission != tool.CommandSandboxPermissionUseDefault {
			return nil
		}
		return guardianCommandPrelaunchFailure(event)
	}
	return nil
}

func guardianCommandArgs(args map[string]any, cwd string) (guardianCommandTarget, string, bool) {
	if shell.ValidateRunCommandArgs(args) != nil {
		return guardianCommandTarget{}, "", false
	}
	command, err := argparse.String(args, "command", true)
	if err != nil || strings.TrimSpace(command) == "" {
		return guardianCommandTarget{}, "", false
	}
	dir, err := argparse.String(args, "workdir", false)
	if err != nil {
		return guardianCommandTarget{}, "", false
	}
	dir = sandbox.CommandDirectory(cwd, strings.TrimSpace(dir))
	tty, _ := argparse.Bool(args, "tty", false)
	permission, _ := argparse.String(args, "sandbox_permissions", false)
	permission, _ = tool.NormalizeCommandSandboxPermission(permission, true)
	return guardianCommandTarget{command: strings.TrimSpace(command), workdir: filepath.Clean(dir), tty: tty}, permission, true
}

func guardianCommandPrelaunchFailure(event *session.Event) *guardianCommandFailure {
	caelis, _ := event.Meta["caelis"].(map[string]any)
	runtime, _ := caelis["runtime"].(map[string]any)
	binding, _ := runtime["binding"].(map[string]any)
	task, _ := runtime["task"].(map[string]any)
	if binding["task_result"] != true || task["kind"] != "command" || task["state"] != "failed" || task["running"] != false ||
		task["session_id"] != nil || task["terminal_id"] != nil || event.Tool.Status != "failed" || event.Tool.Outcome != session.ToolOutcomeFailed ||
		event.Tool.ProcessingFailure != nil {
		return nil
	}
	detail := strings.TrimSpace(event.Tool.Error)
	// Only these Runtime errors identify ACL preparation before the Windows
	// command backend starts a process. Ordinary stderr cannot prove this fact.
	if !strings.HasPrefix(detail, "impl/sandbox/windows: recover prepared workspace ACL receipts:") &&
		!strings.HasPrefix(detail, "impl/sandbox/windows: apply exact ACL receipt to ") {
		return nil
	}
	return &guardianCommandFailure{Sequence: event.Seq, CallID: event.Tool.ID, Error: guardianFold(detail, 2048)}
}
