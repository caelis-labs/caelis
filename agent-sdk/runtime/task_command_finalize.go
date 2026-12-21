package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/commanddiag"
)

// finalizeTerminalCommand owns terminal Result reconciliation, diagnostics,
// durable completion, and live-registry removal. Running observations never
// enter this path.
func (tm *taskRuntime) finalizeTerminalCommand(
	ctx context.Context,
	task *commandTask,
	status sandbox.SessionStatus,
) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, fmt.Errorf("task is required")
	}
	if status.Running {
		return taskapi.Snapshot{}, fmt.Errorf("terminal command finalization requires a terminal status")
	}
	if err := tm.syncCommandOutput(ctx, task, status); err != nil {
		snapshot, persistErr := tm.markCommandUnknown(context.WithoutCancel(ctx), task, err)
		return snapshot, errors.Join(err, persistErr)
	}

	task.mu.Lock()
	outputText := task.output
	command := task.command
	cancelling := commandCancelPhase(taskStringValue(task.metadata["command_phase"]))
	state := stateFromStatus(status)
	task.state = state
	task.running = false
	task.metadata = map[string]any{
		"task_id":     task.ref.TaskID,
		"task_kind":   string(taskapi.KindCommand),
		"state":       string(state),
		"running":     false,
		"session_id":  task.ref.SessionID,
		"terminal_id": task.ref.TerminalID,
	}
	task.retainParentRelationLocked()
	if status.Terminal.TerminalID != "" {
		task.metadata["terminal_id"] = status.Terminal.TerminalID
	}
	task.mu.Unlock()

	result, resultErr := task.session.Result(ctx)
	stdoutText := result.Stdout
	stderrText := result.Stderr
	finalText := terminalFinalText(outputText, stdoutText, stderrText, resultErr)
	finalOutputText := terminalOutputText(outputText, stdoutText, stderrText)
	if state == taskapi.StateUnknownOutcome || state == taskapi.StateCancelled {
		// A missing receipt or cancellation error is not command output.
		finalText = finalOutputText
	}
	hint := commanddiag.Hint(commanddiag.Input{
		Command:  command,
		Stdout:   result.Stdout,
		Stderr:   result.Stderr,
		Error:    firstNonEmpty(strings.TrimSpace(result.Error), errorText(resultErr)),
		ExitCode: result.ExitCode,
		Route:    result.Route,
		Backend:  result.Backend,
	})

	task.mu.Lock()
	if !task.outputState.exact {
		task.reconcileFinalOutputLocked(finalOutputText)
	}
	exactStartCursor := task.outputState.frontier.base
	exactOutputDelta := ""
	finalOutputCursor := max(task.outputCursorLocked(), int64(len([]byte(finalOutputText))))
	if task.outputState.exact {
		originalOutputBytes := len([]byte(task.output))
		exactOutputDelta = commandObservationWindow(task.output)
		if len([]byte(exactOutputDelta)) < originalOutputBytes {
			task.metadata["output_window_truncated"] = true
		}
		finalOutputCursor = task.outputCursorLocked()
	}
	task.outputState.frontier.model = max(task.outputState.frontier.model, finalOutputCursor)
	task.commitOutputResumeCheckpointLocked()
	task.metadata["output_cursor"] = finalOutputCursor
	task.metadata["model_output_cursor"] = task.outputState.frontier.model
	task.metadata["output_checkpoint_available"] = task.outputState.checkpoint.available
	task.metadata["output_checkpoint_coherent"] = task.outputState.checkpoint.coherent
	task.metadata["output_recovery_gap"] = task.outputState.checkpoint.gap
	task.result = map[string]any{
		"state": string(state),
	}
	if taskOutputHasNonBlankLine(finalText) && strings.TrimSpace(finalText) != noOutputPlaceholder {
		task.result["result"] = finalText
	}
	if commandExitCodeAvailable(state, result.ExitCode, resultErr) {
		task.result["exit_code"] = result.ExitCode
	}
	noOutputError := strings.TrimSpace(finalText) == noOutputPlaceholder && !sandbox.IsCommandExit(resultErr)
	if detail, ok := sandbox.SandboxPermissionDetail(result, resultErr); ok {
		task.result["error"] = detail
		task.result["error_code"] = string(tool.ErrorCodeSandboxDenied)
	} else if resultErr != nil && (state == taskapi.StateUnknownOutcome || noOutputError) {
		task.result["error"] = strings.TrimSpace(resultErr.Error())
		if code, _ := tool.ErrorPayload(resultErr)["error_code"].(string); code != "" {
			task.result["error_code"] = code
		}
	}
	if hint != "" {
		task.result["system_hint"] = hint
	}
	// Preserve the actual execution boundary and bounded output symptoms
	// before any projection, truncation or incremental Task observation.
	task.metadata["command_route"] = string(result.Route)
	task.metadata["command_backend"] = string(result.Backend)
	if state == taskapi.StateFailed && result.ExitCode != 0 {
		switch {
		case strings.Contains(finalOutputText, "HTTP 401"), strings.Contains(finalOutputText, "401 Unauthorized"):
			task.metadata["output_signal"] = "HTTP 401"
		case strings.Contains(finalOutputText, "Access to a CIM resource was not available"):
			task.metadata["output_signal"] = "CIM resource unavailable"
		case (strings.Contains(finalOutputText, "crashpad") || strings.Contains(finalOutputText, "Crashpad")) && strings.Contains(finalOutputText, "pipe"):
			task.metadata["output_signal"] = "Crashpad pipe diagnostic"
		}
	}
	task.emitOutputTerminalLocked(state, status, commandExitCodeAvailable(state, result.ExitCode, resultErr))
	snapshot := commandObservationSnapshot(task.snapshotLocked(status), exactStartCursor, exactOutputDelta)
	entry := task.entrySnapshot(tm.runtime.now())
	// A peer wait can reopen the yielded handle before this batch commits
	// its tool events. Cancel may never emit a result. Keep the bounded
	// terminal receipt in both cases, without replaying observation deltas.
	if text, ok := task.result["result"].(string); (task.yielded || cancelling) && ok {
		entry.Result["result"], _ = tool.TruncateText(text, tool.DefaultTruncationPolicy())
	}
	task.mu.Unlock()
	if err := tm.persistTaskEntry(ctx, entry); err != nil {
		return snapshot, err
	}
	tm.removeCommandTask(task)
	return snapshot, nil
}
