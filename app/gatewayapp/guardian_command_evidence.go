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
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/internal/jsonvalue"
	"github.com/caelis-labs/caelis/internal/kernel"
)

const (
	guardianCommandEvidencePage  = 96
	guardianCommandEvidencePages = 8
)

type guardianCommandObservation struct {
	Sequence  uint64 `json:"sequence"`
	CallID    string `json:"tool_call_id"`
	ItemID    string `json:"item_id"`
	TaskID    string `json:"task_id"`
	Handle    string `json:"handle"`
	State     string `json:"state"`
	Route     string `json:"command_route,omitempty"`
	Backend   string `json:"command_backend,omitempty"`
	Error     string `json:"error,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
	ExitCode  *int64 `json:"exit_code,omitempty"`
	Signal    string `json:"output_signal,omitempty"`
}

type guardianCommandTarget struct {
	command string
	workdir string
	tty     bool
}

// Read original occurrences across compact checkpoints, including Runtime
// mirrors. Prior command text or a model-supplied handle alone cannot select
// a receipt. Observations are scoped to one review and never enter history.
func guardianPriorCommandObservation(ctx context.Context, service session.Service, req kernel.ApprovalReviewRequest) *guardianCommandObservation {
	current := req.RuntimeRequest
	origin := current.Origin
	if origin == nil || origin.Role != approval.RoleMain || origin.Endpoint != approval.EndpointBuiltin || origin.SessionID != req.SessionRef.SessionID ||
		current.Execution.SessionID != req.SessionRef.SessionID || current.Execution.TurnID == "" || current.Execution.ItemID == "" ||
		current.Call.ID == "" || current.Call.Name != shell.RunCommandToolName || current.Tool.Name != shell.RunCommandToolName || !filepath.IsAbs(origin.WorkingDirectory) ||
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
	// Walk backwards in bounded windows. Stop at the newest matching
	// invocation, even if it has no result or an older Task finished later.
	var results []*session.Event
	foundCurrent := false
	through := cut.ThroughSeq
	for range guardianCommandEvidencePages {
		start := max(through, guardianCommandEvidencePage) - guardianCommandEvidencePage
		page, err := reader.EventsPage(ctx, session.EventPageRequest{
			SessionRef: req.SessionRef, AfterSeq: start, ThroughSeq: through, Limit: guardianCommandEvidencePage, Visibility: session.EventPageAllDurable,
		})
		if err != nil || page.HasMore {
			return nil
		}
		for i := len(page.Events) - 1; i >= 0; i-- {
			e := page.Events[i]
			if !guardianCommandEvent(e, current.Execution) {
				continue
			}
			t := e.Tool
			if !foundCurrent {
				if t.Execution == current.Execution && t.Name == current.Call.Name && t.ID == current.Call.ID && session.EventTypeOf(e) == session.EventTypeToolCall {
					anchored, route, valid := guardianCommandArgs(t.Input, origin.WorkingDirectory)
					if !valid || anchored != target || route != permission {
						return nil
					}
					foundCurrent = true
				}
				continue
			}
			if session.EventTypeOf(e) == session.EventTypeToolResult {
				if t.Name == shell.RunCommandToolName || t.Name == tasktool.ToolName {
					results = append(results, e)
				}
				continue
			}
			if t.Name != shell.RunCommandToolName || session.EventTypeOf(e) != session.EventTypeToolCall {
				continue
			}
			previous, permission, valid := guardianCommandArgs(t.Input, origin.WorkingDirectory)
			if valid && previous == target {
				return guardianCommandReceipt(e, results, permission)
			}
		}
		if start == 0 {
			break
		}
		through = start
	}
	return nil
}

func guardianCommandEvent(e *session.Event, current tool.InvocationContext) bool {
	if e == nil || e.Tool == nil || e.Tool.Binding != nil || e.ChildOrigin != nil || e.Scope != nil && e.Scope.Participant.ID != "" {
		return false
	}
	execution := e.Tool.Execution
	if execution.SessionID != current.SessionID || execution.TurnID != current.TurnID || execution.ItemID == "" {
		return false
	}
	return session.IsCanonicalHistoryEvent(e) || session.IsMirror(e) && e.Scope != nil && e.Scope.Source == "runtime_tool"
}

func guardianTaskMeta(e *session.Event) map[string]any {
	if e.Tool.ProcessingFailure != nil {
		return nil
	}
	caelis, _ := e.Meta["caelis"].(map[string]any)
	runtime, _ := caelis["runtime"].(map[string]any)
	binding, _ := runtime["binding"].(map[string]any)
	if binding["task_result"] != true {
		return nil
	}
	task, _ := runtime["task"].(map[string]any)
	return task
}

func guardianCommandParent(task map[string]any, id string) bool {
	return id != "" && task["kind"] == "command" && task["parent_call"] == id && task["parent_tool"] == shell.RunCommandToolName
}

// Results are in reverse source order. An asynchronous observation must
// match both the Task identity and the parent of the original invocation.
func guardianCommandReceipt(call *session.Event, results []*session.Event, permission string) *guardianCommandObservation {
	for i, e := range results {
		if e.Tool.Name != shell.RunCommandToolName || e.Tool.Execution != call.Tool.Execution || e.Tool.ID != call.Tool.ID || e.Seq <= call.Seq {
			continue
		}
		task := guardianTaskMeta(e)
		if !guardianCommandParent(task, call.Tool.ID) || jsonvalue.StringAt(task, "task_id") == "" || jsonvalue.StringAt(task, "handle") == "" {
			return nil
		}
		if permission == tool.CommandSandboxPermissionUseDefault {
			if failure := guardianCommandPrelaunchFailure(e, task); failure != nil {
				return failure
			}
		}
		for _, later := range results[:i] {
			if later.Tool.Name != tasktool.ToolName {
				continue
			}
			meta := guardianTaskMeta(later)
			commands, ok := meta["commands"].([]any)
			if !ok {
				commands = []any{meta}
			}
			for _, entry := range commands {
				command, _ := entry.(map[string]any)
				if guardianCommandParent(command, call.Tool.ID) && command["task_id"] == task["task_id"] && command["handle"] == task["handle"] {
					return guardianObservedCommand(call, later, command)
				}
			}
		}
		return guardianObservedCommand(call, e, task)
	}
	return nil
}

func guardianObservedCommand(call, event *session.Event, task map[string]any) *guardianCommandObservation {
	// Decode only the Runtime summary. Never quote stdout, stderr, a
	// justification or the model-visible result as a Runtime diagnostic.
	obs := guardianCommandObservation{Sequence: event.Seq, CallID: call.Tool.ID, ItemID: call.Tool.Execution.ItemID}
	obs.Handle, _ = task["handle"].(string)
	obs.TaskID, _ = task["task_id"].(string)
	obs.State, _ = task["state"].(string)
	if obs.Handle == "" || obs.TaskID == "" {
		return nil
	}
	switch obs.State {
	case "running", "waiting_approval", "waiting_input", "unknown_outcome", "cancelled", "terminated", "interrupted":
		// A live or unconfirmed execution supplies no failure evidence.
	case "failed", "completed":
		obs.Route, _ = task["command_route"].(string)
		obs.Backend, _ = task["command_backend"].(string)
		exit, ok := jsonvalue.Int64At(task, "exit_code")
		if task["running"] != false || !ok || obs.Route != string(sandbox.RouteSandbox) && obs.Route != string(sandbox.RouteHost) {
			return nil
		}
		obs.ExitCode = &exit
		if obs.State == "failed" && exit != 0 {
			obs.Signal, _ = task["output_signal"].(string)
			obs.ErrorCode, _ = task["error_code"].(string)
		}
	default:
		return nil
	}
	return &obs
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

func guardianCommandPrelaunchFailure(event *session.Event, task map[string]any) *guardianCommandObservation {
	if task["state"] != "failed" || task["running"] != false ||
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
	id, _ := task["task_id"].(string)
	handle, _ := task["handle"].(string)
	return &guardianCommandObservation{Sequence: event.Seq, CallID: event.Tool.ID, ItemID: event.Tool.Execution.ItemID, TaskID: id, Handle: handle, State: "prelaunch_failure", Error: guardianFold(detail, 2048)}
}
