package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

// Terminals provides command inspection and process control over this Runtime's tasks.
func (r *Runtime) Terminals() taskapi.TerminalController {
	if r == nil || r.tasks == nil {
		return nil
	}
	return terminalService{tasks: r.tasks}
}

type terminalService struct {
	tasks *taskRuntime
}

func (s terminalService) Read(ctx context.Context, ref taskapi.TerminalRef) (taskapi.TerminalSnapshot, error) {
	ref = taskapi.NormalizeTerminalRef(ref)
	task, err := s.resolveTerminalCommand(ctx, ref)
	if err != nil {
		return taskapi.TerminalSnapshot{}, err
	}
	commandSession := task.observableCommandSession()
	var status sandbox.SessionStatus
	if commandSession != nil {
		status, err = commandSession.Status(ctx)
	} else {
		status, err = commandStatusWithoutSession(task)
	}
	if err != nil {
		return taskapi.TerminalSnapshot{}, err
	}
	task.mu.Lock()
	callback := task.outputState.callback
	task.mu.Unlock()
	if commandSession != nil && !callback {
		if err := s.tasks.syncCommandOutput(ctx, task, status); err != nil {
			return taskapi.TerminalSnapshot{}, err
		}
	}
	task.mu.Lock()
	snapshot := terminalCommandSnapshotLocked(task, status)
	producerPending := task.running && !taskapi.IsTerminalState(task.state)
	cleanupPending := task.startCleanupErr != nil
	task.mu.Unlock()
	// A yielded Task's durable lifecycle may still say running. Terminal reads
	// inspect the producer without consuming model output or finalizing the
	// Task. Status reports the process's settled exit independently of the
	// startup outcome recorded by the Task.
	if cleanupPending {
		snapshot.Running = status.Running
		snapshot.SupportsInput = false
	} else if producerPending && commandSession != nil && !status.Running {
		snapshot.Running = false
		snapshot.SupportsInput = false
		snapshot.State = string(stateFromStatus(status))
		if status.ExitCode >= 0 || status.Outcome == "" {
			code := status.ExitCode
			snapshot.ExitCode = &code
		}
	}
	return snapshot, nil
}

func (s terminalService) Wait(ctx context.Context, ref taskapi.TerminalRef) (taskapi.TerminalSnapshot, error) {
	ref = taskapi.NormalizeTerminalRef(ref)
	for {
		task, err := s.resolveTerminalCommand(ctx, ref)
		if err != nil {
			return taskapi.TerminalSnapshot{}, err
		}
		task.mu.Lock()
		settled := taskapi.IsTerminalState(task.state) && task.startCleanupErr == nil
		task.mu.Unlock()
		if settled {
			return s.Read(ctx, ref)
		}
		if task.commandOutcomeUnattached() || (task.observableCommandSession() == nil && !task.hasLiveContinuation()) {
			return s.Read(ctx, ref)
		}
		process := task.observableCommandSession()
		if process == nil {
			if !task.waitForCommandProducer(ctx, taskWaitMaxYield) && ctx.Err() != nil {
				return taskapi.TerminalSnapshot{}, ctx.Err()
			}
			continue
		}
		// Terminal clients observe the producer. Task wait is model-facing and
		// consumes its output cursor; using it here loses output for a later Task
		// call and can finalize the Task before the model receives its result.
		if _, err := process.Wait(ctx, taskWaitMaxYield); err != nil {
			return taskapi.TerminalSnapshot{}, err
		}
		observed, err := s.Read(ctx, ref)
		if err != nil {
			return taskapi.TerminalSnapshot{}, err
		}
		if !observed.Running {
			return observed, nil
		}
	}
}

func (s terminalService) Kill(ctx context.Context, ref taskapi.TerminalRef) error {
	task, err := s.resolveTerminalCommand(ctx, taskapi.NormalizeTerminalRef(ref))
	if err != nil {
		return err
	}
	commandSession := task.observableCommandSession()
	if commandSession == nil {
		return fmt.Errorf("command Task has no live sandbox Session")
	}
	return commandSession.Terminate(ctx)
}

func (s terminalService) Release(ctx context.Context, ref taskapi.TerminalRef) error {
	task, err := s.resolveTerminalCommand(ctx, taskapi.NormalizeTerminalRef(ref))
	if err != nil {
		return err
	}
	commandSession := task.observableCommandSession()
	if commandSession == nil {
		return nil
	}
	status, err := commandSession.Status(ctx)
	if err != nil {
		return err
	}
	if status.Running {
		return commandSession.Terminate(ctx)
	}
	return nil
}

func (s terminalService) resolveTerminalCommand(ctx context.Context, ref taskapi.TerminalRef) (*commandTask, error) {
	if s.tasks == nil {
		return nil, fmt.Errorf("terminal service is unavailable")
	}
	if err := taskapi.ValidateTerminalRef(ref); err != nil {
		return nil, err
	}
	return s.tasks.lookupCommand(ctx, session.SessionRef{SessionID: ref.SessionID}, ref.TaskID)
}

func commandStatusWithoutSession(task *commandTask) (sandbox.SessionStatus, error) {
	if task == nil {
		return sandbox.SessionStatus{}, fmt.Errorf("command Task is required")
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if taskStringValue(task.metadata["command_phase"]) == commandPhaseWaitingApproval {
		return sandbox.SessionStatus{Running: task.running, UpdatedAt: task.createdAt}, nil
	}
	if task.running || !taskapi.IsTerminalState(task.state) {
		return sandbox.SessionStatus{}, fmt.Errorf("command Task %q has no observable sandbox Session", task.ref.TaskID)
	}
	return sandbox.SessionStatus{
		Terminal: sandbox.TerminalRef{
			SessionID: strings.TrimSpace(task.ref.SessionID), TerminalID: strings.TrimSpace(task.ref.TerminalID),
		},
		Running: false, StartedAt: task.createdAt, UpdatedAt: task.createdAt,
	}, nil
}

func terminalCommandSnapshotLocked(task *commandTask, status sandbox.SessionStatus) taskapi.TerminalSnapshot {
	if task == nil {
		return taskapi.TerminalSnapshot{}
	}
	resultText := firstNonBlankTaskOutput(taskRawStringValue(task.result["result"]), task.output, noOutputPlaceholder)
	ref := taskapi.TerminalRef{
		SessionID: strings.TrimSpace(task.sessionRef.SessionID), TaskID: strings.TrimSpace(task.ref.TaskID),
		TerminalID: firstNonEmpty(strings.TrimSpace(status.Terminal.TerminalID), strings.TrimSpace(task.ref.TerminalID)),
	}
	snapshot := taskapi.TerminalSnapshot{
		Ref: ref, State: string(task.state), Running: task.running,
		SupportsInput: status.SupportsInput && task.running, StartedAt: status.StartedAt, UpdatedAt: status.UpdatedAt,
	}
	snapshot.Output = task.output
	snapshot.Truncated = task.outputState.frontier.base > 0
	if !task.running {
		snapshot.FinalResult = resultText
		if code, ok := parseIntArgValue(task.result["exit_code"]); ok {
			snapshot.ExitCode = &code
		}
	}
	return taskapi.CloneTerminalSnapshot(snapshot)
}

var _ taskapi.TerminalProvider = (*Runtime)(nil)
