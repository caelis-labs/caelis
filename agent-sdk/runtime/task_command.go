package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
)

const (
	commandPhaseIntent          = "command_intent"
	commandPhaseWaitingApproval = "command_waiting_approval"
	commandPhaseEffectClaimed   = "command_effect_claimed"
	commandPhaseRunning         = "command_running"
	commandPhaseStartFailed     = "command_start_failed"
	commandPhaseUnknown         = "command_unknown_outcome"
	commandPhaseCancelClaimed   = "command_cancel_claimed"
	commandPhaseCancelUnknown   = "command_cancel_unknown_outcome"
	commandPhaseCancelApplied   = "command_cancel_effect_applied"

	commandStreamOutputCursorMeta = "stream_output_cursor"
)

// commandToolError is a command-local rejection or a process start failure
// whose outcome has already been recorded on its Task.
type commandToolError struct{ error }

func (e *commandToolError) Unwrap() error { return e.error }

func isCommandToolError(err error) bool {
	//nolint:errorlint // A joined error may also contain a failure to settle the Task.
	_, ok := err.(*commandToolError)
	return ok
}

// runningCommandWaitError records a failed wait that Status reconciled to a
// live command on its original Task.
type runningCommandWaitError struct{ error }

func (e *runningCommandWaitError) Unwrap() error { return e.error }

func commandRequestDigest(req taskapi.CommandStartRequest) (string, error) {
	payload := struct {
		Command     string              `json:"command"`
		Workdir     string              `json:"workdir"`
		TTY         bool                `json:"tty"`
		Timeout     time.Duration       `json:"timeout"`
		ParentCall  string              `json:"parent_call"`
		Constraints sandbox.Constraints `json:"constraints"`
		OperationID string              `json:"operation_id,omitempty"`
	}{strings.TrimSpace(req.Command), strings.TrimSpace(req.Workdir), req.TTY, req.Timeout, strings.TrimSpace(req.ParentCall), req.Constraints, strings.TrimSpace(req.OperationID)}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (tm *taskRuntime) StartCommand(
	ctx context.Context,
	activeSession session.Session,
	ref session.SessionRef,
	runtime sandbox.Runtime,
	req taskapi.CommandStartRequest,
) (taskapi.Snapshot, error) {
	var outputTask *commandTask
	sandboxReq := sandbox.CommandRequest{
		Command:     strings.TrimSpace(req.Command),
		Dir:         strings.TrimSpace(req.Workdir),
		TTY:         req.TTY,
		Timeout:     req.Timeout,
		Constraints: req.Constraints,
		OnOutput: func(chunk sandbox.OutputChunk) {
			if chunk.Text == "" {
				return
			}
			if outputTask != nil {
				outputTask.appendSandboxOutput(chunk)
			}
		},
	}
	taskID, err := taskIDForOperation(ref, firstNonEmpty(req.OperationID, req.ParentCall))
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	requestDigest, err := commandRequestDigest(req)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	if tm.store != nil {
		if _, ok := tm.store.(taskapi.CASStore); !ok {
			return taskapi.Snapshot{}, errors.New("durable command start requires task.CASStore")
		}
	}
	release, claimed := tm.tryClaimSubagentOperation(ref, taskID)
	if !claimed {
		if _, continuation := ctx.Value(taskStartPermitKey{}).(taskStartPermit); continuation {
			release, err = tm.waitForTaskOperationClaim(ctx, ref, taskID)
			if err != nil {
				return taskapi.Snapshot{}, err
			}
			claimed = true
		}
	}
	if !claimed {
		return taskapi.Snapshot{}, fmt.Errorf("command %q already has an operation in progress", taskID)
	}
	defer release()
	task, created, err := tm.prepareCommandClaimed(ctx, activeSession, ref, taskID, requestDigest, req, commandExecutionForRequest(req))
	if err != nil {
		if task != nil {
			return task.snapshotWithoutSession(tm.runtime.now()), err
		}
		return taskapi.Snapshot{}, err
	}
	outputTask = task
	tm.bindCommandOutput(ctx, task, created)
	return tm.resumeCommandStart(ctx, task, runtime, sandboxReq, req)
}

// prepareCommandClaimed persists the complete intent before any approval or
// process effect. Its caller holds the short Session-scoped mutation claim.
func (tm *taskRuntime) prepareCommandClaimed(ctx context.Context, activeSession session.Session, ref session.SessionRef, taskID, requestDigest string, req taskapi.CommandStartRequest, execution commandExecutionSpec) (*commandTask, bool, error) {
	if existing, ok, existingErr := tm.existingCommandForStart(ctx, ref, taskID, requestDigest); existingErr != nil {
		return nil, false, existingErr
	} else if ok {
		return existing, false, nil
	}
	handle, err := tm.reserveTaskHandle(ctx, activeSession, ref, taskapi.KindCommand, "command", "")
	if err != nil {
		return nil, false, err
	}
	now := tm.runtime.now()
	createdTask := &commandTask{
		ref: taskapi.Ref{
			TaskID: taskID,
		},
		handle:        handle,
		sessionRef:    session.NormalizeSessionRef(ref),
		command:       strings.TrimSpace(req.Command),
		workdir:       strings.TrimSpace(req.Workdir),
		tty:           req.TTY,
		parentCall:    strings.TrimSpace(req.ParentCall),
		operationID:   strings.TrimSpace(req.OperationID),
		requestDigest: requestDigest,
		title:         shell.RunCommandToolName + " " + strings.TrimSpace(req.Command),
		createdAt:     now,
		state:         taskapi.StatePrepared,
		running:       false,
		outputState: commandOutputState{
			callback: true,
			exact:    true,
			checkpoint: commandOutputCheckpoint{
				available: true,
				coherent:  true,
			},
			resume: commandOutputCheckpoint{
				available: true,
				coherent:  true,
			},
		},
		metadata: map[string]any{
			"task_id": taskID, "handle": handle, "task_kind": string(taskapi.KindCommand),
			"state": string(taskapi.StatePrepared), "running": false,
			"command_phase":               commandPhaseIntent,
			"command_request_digest":      requestDigest,
			"parent_call":                 strings.TrimSpace(req.ParentCall),
			"parent_tool":                 shell.RunCommandToolName,
			"output_checkpoint_available": true,
			"output_checkpoint_coherent":  true,
		},
		result: map[string]any{"state": string(taskapi.StatePrepared)},
	}
	createdTask.execution = execution
	if execution.Approval != nil {
		createdTask.state, createdTask.running = taskapi.StateWaitingApproval, true
		createdTask.metadata["command_phase"] = commandPhaseWaitingApproval
		createdTask.metadata["state"] = string(createdTask.state)
		createdTask.metadata["running"] = true
		createdTask.result["state"] = string(createdTask.state)
	}
	intent := createdTask.entrySnapshot(now)
	if err := tm.persistTaskEntry(ctx, intent); err != nil {
		return createdTask, true, err
	}
	applyCommandEntry(createdTask, intent)
	tm.installCommandTask(createdTask)
	return createdTask, true, nil
}

func (tm *taskRuntime) bindCommandOutput(ctx context.Context, task *commandTask, originComplete bool) {
	if tm == nil || task == nil {
		return
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.outputObserver != nil {
		return
	}
	if !task.running && taskapi.IsTerminalState(task.state) {
		task.outputObserver = taskapi.NopOutputObserver()
		task.outputTerminal = true
		return
	}
	if tm.runtime == nil || tm.runtime.taskOutput == nil {
		task.outputObserver = taskapi.NopOutputObserver()
		return
	}
	task.outputObserver = tm.runtime.taskOutput.BindTaskOutput(ctx, taskapi.OutputBinding{
		SessionID: strings.TrimSpace(task.sessionRef.SessionID),
		TaskID:    strings.TrimSpace(task.ref.TaskID), TerminalID: strings.TrimSpace(task.ref.TerminalID),
		Kind: taskapi.KindCommand, StartsAtTaskOrigin: originComplete,
	})
}

// resumeCommandStart advances only phases whose external effect has not yet
// been claimed. Once command_effect_claimed is durable, retries must reconcile
// the existing outcome rather than call sandbox.Start again.
func (tm *taskRuntime) resumeCommandStart(
	ctx context.Context,
	task *commandTask,
	runtime sandbox.Runtime,
	sandboxReq sandbox.CommandRequest,
	req taskapi.CommandStartRequest,
) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, errors.New("command task is required")
	}
	task.mu.Lock()
	phase := taskStringValue(task.metadata["command_phase"])
	running := task.running
	claim := task.entrySnapshot(tm.runtime.now())
	work, execution := task.continuation, task.execution
	task.mu.Unlock()
	permit, permitted := ctx.Value(taskStartPermitKey{}).(taskStartPermit)
	awaiting := phase == commandPhaseWaitingApproval && permitted && permit.taskID == task.ref.TaskID && permit.work == work
	if !awaiting && (phase != commandPhaseIntent || running) {
		return tm.snapshotExistingCommand(ctx, task, req.Yield)
	}
	claim.State = taskapi.StateRunning
	claim.Running = true
	claim.Metadata = session.CloneState(claim.Metadata)
	claim.Metadata["state"] = string(taskapi.StateRunning)
	claim.Metadata["running"] = true
	claim.Metadata["command_phase"] = commandPhaseEffectClaimed
	claim.Result = map[string]any{
		"state": string(taskapi.StateRunning),
	}
	commit := func() error {
		if awaiting && execution.Approval != nil && !execution.Approval.Deadline.IsZero() && !time.Now().Before(execution.Approval.Deadline) {
			return context.DeadlineExceeded
		}
		return tm.persistTaskEntry(ctx, claim)
	}
	var err error
	if awaiting {
		err = permit.work.claim(commit)
	} else {
		err = commit()
	}
	if err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	applyCommandEntry(task, claim)
	return tm.startClaimedCommand(ctx, task, runtime, sandboxReq, req)
}

func (tm *taskRuntime) startClaimedCommand(
	ctx context.Context,
	task *commandTask,
	runtime sandbox.Runtime,
	sandboxReq sandbox.CommandRequest,
	req taskapi.CommandStartRequest,
) (taskapi.Snapshot, error) {
	now := tm.runtime.now()
	sessionHandle, err := runtime.Start(ctx, sandboxReq)
	if err != nil {
		return tm.handleCommandStartFailure(ctx, task, sessionHandle, err)
	}
	if sessionHandle == nil {
		return tm.handleCommandStartFailure(ctx, task, nil, errors.New("sandbox start returned no session"))
	}
	task.mu.Lock()
	task.session = sessionHandle
	task.ref.SessionID = strings.TrimSpace(sessionHandle.Ref().SessionID)
	task.ref.TerminalID = strings.TrimSpace(sessionHandle.Terminal().TerminalID)
	task.state = taskapi.StateRunning
	task.running = true
	status, statusErr := sessionHandle.Status(ctx)
	if statusErr != nil {
		status = sandbox.SessionStatus{
			SessionRef: sessionHandle.Ref(), Terminal: sessionHandle.Terminal(),
			Running: true, UpdatedAt: now,
		}
	}
	task.supportsInput = status.SupportsInput
	task.metadata["state"] = string(taskapi.StateRunning)
	task.metadata["running"] = true
	task.metadata["session_id"] = task.ref.SessionID
	task.metadata["terminal_id"] = task.ref.TerminalID
	task.metadata["command_phase"] = commandPhaseRunning
	task.result = map[string]any{"state": string(taskapi.StateRunning), "task_id": task.ref.TaskID}
	task.notifyCommandOutputChangeLocked()
	task.mu.Unlock()
	tm.installCommandTask(task)
	task.mu.Lock()
	runningEntry := task.entrySnapshot(tm.runtime.now())
	task.mu.Unlock()
	if err := tm.persistTaskEntry(ctx, runningEntry); err != nil {
		task.mu.Lock()
		task.startCleanupErr = err
		task.supportsInput = false
		task.mu.Unlock()
		status, settled, cleanupErr := terminateFailedCommandStart(ctx, sessionHandle)
		if !settled {
			return tm.retainCommandWithUnconfirmedExit(ctx, task, status, err, cleanupErr)
		}
		snapshot, persistErr := tm.finalizeCommandStartCleanup(ctx, task, status, err)
		return snapshot, errors.Join(err, cleanupErr, persistErr)
	}
	if req.Observer != nil {
		task.mu.Lock()
		snapshot := task.snapshotLocked(status)
		task.mu.Unlock()
		req.Observer.ObserveTaskSnapshot(snapshot)
	}
	snapshot, err := tm.waitCommandCompletion(ctx, task, req.Yield)
	return snapshot, err
}

func applyCommandEntry(task *commandTask, entry *taskapi.Entry) {
	if task == nil || entry == nil {
		return
	}
	task.mu.Lock()
	stateChanged := task.state != entry.State || task.running != entry.Running
	task.operationID = taskSpecString(entry.Spec, "operation_id")
	task.revision = entry.Revision
	task.handle = firstNonEmpty(entry.Handle, taskSpecString(entry.Spec, "handle"), taskStringValue(entry.Metadata["handle"]))
	task.state = entry.State
	task.running = entry.Running
	task.supportsInput = entry.SupportsInput
	task.result = session.CloneState(entry.Result)
	task.metadata = session.CloneState(entry.Metadata)
	if execution, err := commandExecutionFromEntry(entry); err == nil {
		task.execution = execution
	}
	if sessionID := strings.TrimSpace(entry.Terminal.SessionID); sessionID != "" {
		task.ref.SessionID = sessionID
	}
	if terminalID := strings.TrimSpace(entry.Terminal.TerminalID); terminalID != "" {
		task.ref.TerminalID = terminalID
	}
	if stateChanged {
		task.notifyCommandOutputChangeLocked()
	}
	task.mu.Unlock()
}

func (tm *taskRuntime) existingCommandForStart(ctx context.Context, ref session.SessionRef, taskID, requestDigest string) (*commandTask, bool, error) {
	if tm.store == nil {
		tm.mu.RLock()
		cached := tm.tasks[taskID]
		tm.mu.RUnlock()
		if cached == nil {
			return nil, false, nil
		}
		cached.mu.Lock()
		storedDigest := cached.requestDigest
		cached.mu.Unlock()
		if storedDigest != requestDigest {
			return nil, false, fmt.Errorf("command identity %q was reused with a different request", taskID)
		}
		return cached, true, nil
	}
	entry, err := tm.store.Get(ctx, taskID)
	if errorcode.Is(err, errorcode.NotFound) {
		return nil, false, nil
	}
	if err != nil {
		listed, listErr := tm.store.ListSession(ctx, ref)
		if listErr != nil {
			return nil, false, errors.Join(err, listErr)
		}
		for _, candidate := range listed {
			if strings.TrimSpace(candidate.TaskID) == taskID {
				entry = candidate
				break
			}
		}
		if entry == nil {
			return nil, false, nil
		}
	}
	if entry == nil {
		return nil, false, nil
	}
	if !storedTaskEntryMatches(entry, ref, taskapi.KindCommand) {
		return nil, false, fmt.Errorf("command identity %q belongs to another Session or Task kind", taskID)
	}
	if storedDigest := taskSpecString(entry.Spec, "command_request_digest"); storedDigest != requestDigest {
		return nil, false, fmt.Errorf("command identity %q was reused with a different request", taskID)
	}
	command, err := tm.commandFromDurableEntry(entry)
	if err != nil {
		return nil, false, err
	}
	tm.installCommandTask(command)
	return command, true, nil
}

func (tm *taskRuntime) snapshotExistingCommand(ctx context.Context, task *commandTask, yield time.Duration) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, fmt.Errorf("command task is required")
	}
	if task.commandOutcomeUnattached() {
		return task.snapshotWithoutSession(tm.runtime.now()), nil
	}
	if task.session == nil {
		return task.snapshotWithoutSession(tm.runtime.now()), nil
	}
	task.mu.Lock()
	running := task.running
	cleanupPending := task.startCleanupErr != nil
	task.mu.Unlock()
	if !running || cleanupPending {
		status, err := task.session.Status(ctx)
		if err != nil {
			return task.snapshotWithoutSession(tm.runtime.now()), err
		}
		if cleanupPending {
			return tm.reconcileCommandStatus(ctx, task, status)
		}
		task.mu.Lock()
		snapshot := task.snapshotLocked(status)
		task.mu.Unlock()
		if _, completed := task.session.(completedTaskSession); completed {
			tm.removeCommandTask(task)
		}
		return snapshot, nil
	}
	return tm.waitCommandCompletion(ctx, task, yield)
}

func (tm *taskRuntime) handleCommandStartFailure(ctx context.Context, task *commandTask, handle sandbox.Session, startErr error) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, startErr
	}
	if handle == nil {
		now := tm.runtime.now()
		task.mu.Lock()
		failed := task.entrySnapshot(now)
		task.mu.Unlock()
		failed.State, failed.Running, failed.SupportsInput = taskapi.StateFailed, false, false
		failed.Metadata["state"] = string(taskapi.StateFailed)
		failed.Metadata["running"] = false
		failed.Metadata["command_phase"] = commandPhaseStartFailed
		failed.Result = map[string]any{"state": string(taskapi.StateFailed), "error": strings.TrimSpace(startErr.Error())}
		if err := tm.persistTaskEntry(context.WithoutCancel(ctx), failed); err != nil {
			return task.snapshotWithoutSession(now), errors.Join(startErr, err)
		}
		applyCommandEntry(task, failed)
		task.mu.Lock()
		task.emitOutputTerminalLocked(taskapi.StateFailed, sandbox.SessionStatus{UpdatedAt: now}, false)
		task.mu.Unlock()
		return task.snapshotWithoutSession(now), &commandToolError{startErr}
	}
	task.mu.Lock()
	task.session = handle
	task.startCleanupErr = startErr
	task.ref.SessionID = strings.TrimSpace(handle.Ref().SessionID)
	task.ref.TerminalID = strings.TrimSpace(handle.Terminal().TerminalID)
	task.metadata["session_id"] = task.ref.SessionID
	task.metadata["terminal_id"] = task.ref.TerminalID
	task.mu.Unlock()
	tm.installCommandTask(task)
	status, settled, cleanupErr := terminateFailedCommandStart(ctx, handle)
	if !settled {
		return tm.retainCommandWithUnconfirmedExit(ctx, task, status, startErr, cleanupErr)
	}
	snapshot, persistErr := tm.finalizeCommandStartCleanup(ctx, task, status, startErr)
	if persistErr == nil {
		return snapshot, &commandToolError{errors.Join(startErr, cleanupErr)}
	}
	return snapshot, errors.Join(startErr, cleanupErr, persistErr)
}

func terminateFailedCommandStart(ctx context.Context, handle sandbox.Session) (sandbox.SessionStatus, bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	cleanupErr := handle.Terminate(cleanupCtx)
	if cleanupErr == nil {
		status, waitErr := handle.Wait(cleanupCtx, taskCancelWait)
		if waitErr == nil {
			if status.Running {
				return status, false, errors.New("command termination has not reached a settled exit")
			}
			return status, true, nil
		}
		cleanupErr = waitErr
	}
	// Status can confirm a settled exit even when the cleanup operation reported an error.
	status, statusErr := handle.Status(cleanupCtx)
	return status, statusErr == nil && !status.Running, errors.Join(cleanupErr, statusErr)
}

func (tm *taskRuntime) finalizeCommandStartCleanup(ctx context.Context, task *commandTask, status sandbox.SessionStatus, cause error) (taskapi.Snapshot, error) {
	reason := "command start state could not be persisted; the sandbox session was terminated"
	if cause != nil && strings.TrimSpace(cause.Error()) != "" {
		reason = strings.TrimSpace(cause.Error())
	}
	now := tm.runtime.now()
	status.SupportsInput = false
	if status.UpdatedAt.IsZero() {
		status.UpdatedAt = now
	}
	task.mu.Lock()
	task.state = taskapi.StateFailed
	task.running = false
	task.metadata = map[string]any{
		"task_id": task.ref.TaskID, "task_kind": string(taskapi.KindCommand),
		"state": string(taskapi.StateFailed), "running": false,
		"session_id": task.ref.SessionID, "terminal_id": task.ref.TerminalID,
		"command_phase": commandPhaseStartFailed,
	}
	task.retainParentRelationLocked()
	task.result = map[string]any{"state": string(taskapi.StateFailed), "error": reason}
	task.emitOutputTerminalLocked(taskapi.StateFailed, status, false)
	task.notifyCommandOutputChangeLocked()
	entry := task.entrySnapshot(now)
	task.mu.Unlock()
	persistErr := tm.persistTaskEntry(context.WithoutCancel(ctx), entry)
	task.mu.Lock()
	task.revision = entry.Revision
	if persistErr == nil {
		task.startCleanupErr = nil
	}
	snapshot := task.snapshotLocked(status)
	task.mu.Unlock()
	if persistErr == nil && tm.store != nil {
		tm.removeCommandTask(task)
	}
	return snapshot, persistErr
}

func (tm *taskRuntime) installCommandTask(task *commandTask) {
	if tm == nil || task == nil {
		return
	}
	tm.mu.Lock()
	tm.tasks[task.ref.TaskID] = task
	tm.rememberTaskHandleLocked(task.sessionRef.SessionID, task.handle)
	sessionID := strings.TrimSpace(task.sessionRef.SessionID)
	found := false
	for _, id := range tm.order[sessionID] {
		if id == task.ref.TaskID {
			found = true
			break
		}
	}
	if !found {
		tm.order[sessionID] = append(tm.order[sessionID], task.ref.TaskID)
	}
	tm.mu.Unlock()
}

func (tm *taskRuntime) removeCommandTask(task *commandTask) {
	if tm == nil || task == nil {
		return
	}
	tm.mu.Lock()
	removed := tm.tasks[task.ref.TaskID] == task
	if removed {
		delete(tm.tasks, task.ref.TaskID)
	}
	tm.mu.Unlock()
	if removed {
		task.mu.Lock()
		if task.stopCancelObserver != nil {
			task.stopCancelObserver()
		}
		task.mu.Unlock()
	}
}

func (tm *taskRuntime) retainCommandWithUnconfirmedExit(
	ctx context.Context,
	task *commandTask,
	status sandbox.SessionStatus,
	startErr error,
	exitErr error,
) (taskapi.Snapshot, error) {
	now := tm.runtime.now()
	reason := "command exit could not be confirmed after startup cleanup"
	status.SessionRef = task.session.Ref()
	status.Terminal = task.session.Terminal()
	status.Running = false
	status.SupportsInput = false
	if status.UpdatedAt.IsZero() {
		status.UpdatedAt = now
	}

	task.mu.Lock()
	task.state = taskapi.StateUnknownOutcome
	task.running = false
	task.metadata = map[string]any{
		"task_id":       task.ref.TaskID,
		"task_kind":     string(taskapi.KindCommand),
		"state":         string(taskapi.StateUnknownOutcome),
		"running":       false,
		"session_id":    task.ref.SessionID,
		"terminal_id":   task.ref.TerminalID,
		"command_phase": commandPhaseUnknown,
	}
	task.retainParentRelationLocked()
	task.result = map[string]any{
		"state": string(taskapi.StateUnknownOutcome),
		"error": reason,
	}
	task.notifyCommandOutputChangeLocked()
	entry := task.entrySnapshot(now)
	task.mu.Unlock()
	recoveryPersistErr := tm.persistTaskEntry(context.WithoutCancel(ctx), entry)

	task.mu.Lock()
	snapshot := task.snapshotLocked(status)
	task.mu.Unlock()
	return snapshot, errors.Join(startErr, exitErr, recoveryPersistErr)
}

// waitCommandCompletion is the claimed lifecycle wait used by RunCommand's
// initial yield and short cancellation reconciliation. It waits for completion
// until the requested yield expires; output activity alone never returns the
// command early.
func (tm *taskRuntime) waitCommandCompletion(ctx context.Context, task *commandTask, yield time.Duration) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, fmt.Errorf("task is required")
	}
	if task.commandOutcomeUnattached() {
		return task.snapshotWithoutSession(tm.runtime.now()), nil
	}
	status, err := task.session.Wait(ctx, yield)
	if err != nil {
		return tm.reconcileCommandWaitError(ctx, task, err)
	}
	return tm.reconcileCommandStatus(ctx, task, status)
}

func (tm *taskRuntime) reconcileCommandWaitError(ctx context.Context, task *commandTask, waitErr error) (taskapi.Snapshot, error) {
	fallback := task.snapshotWithoutSession(tm.runtime.now())
	if task == nil || task.session == nil || ctx.Err() != nil {
		return fallback, waitErr
	}
	status, statusErr := task.session.Status(context.WithoutCancel(ctx))
	task.mu.Lock()
	cleanupPending := task.startCleanupErr != nil
	task.mu.Unlock()
	if cleanupPending && (statusErr != nil || status.Running) {
		return fallback, errors.Join(waitErr, statusErr)
	}
	if statusErr != nil {
		cause := errors.Join(waitErr, statusErr)
		snapshot, persistErr := tm.markCommandUnknown(context.WithoutCancel(ctx), task, cause)
		if persistErr != nil {
			// The last durable snapshot can still say running. Losing the
			// write does not make the command's outcome knowable.
			return snapshot, errorcode.Wrap(errorcode.UnknownOutcome, "", errors.Join(cause, persistErr))
		}
		return snapshot, cause
	}
	if status.Running {
		task.mu.Lock()
		snapshot := task.snapshotLocked(status)
		task.mu.Unlock()
		if snapshot.State == taskapi.StateRunning && snapshot.Running {
			return snapshot, &runningCommandWaitError{waitErr}
		}
		return snapshot, waitErr
	}
	snapshot, completeErr := tm.reconcileCommandStatus(context.WithoutCancel(ctx), task, status)
	if completeErr != nil {
		return snapshot, errors.Join(waitErr, completeErr)
	}
	return snapshot, nil
}

func (tm *taskRuntime) markCommandUnknown(ctx context.Context, task *commandTask, cause error) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, errors.New("task is required")
	}
	reason := strings.TrimSpace(errorText(cause))
	if reason == "" {
		reason = "command outcome could not be confirmed"
	}
	task.mu.Lock()
	phase := taskStringValue(task.metadata["command_phase"])
	entry := task.entrySnapshot(tm.runtime.now())
	task.mu.Unlock()
	entry.State = taskapi.StateUnknownOutcome
	entry.Running = false
	entry.Metadata = session.CloneState(entry.Metadata)
	entry.Metadata["state"] = string(taskapi.StateUnknownOutcome)
	entry.Metadata["running"] = false
	if commandCancelPhase(phase) {
		entry.Metadata["command_phase"] = commandPhaseCancelUnknown
	} else {
		entry.Metadata["command_phase"] = commandPhaseUnknown
	}
	entry.Result = map[string]any{"state": string(taskapi.StateUnknownOutcome), "error": reason}
	if err := tm.persistTaskEntry(ctx, entry); err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	applyCommandEntry(task, entry)
	task.mu.Lock()
	status := sandbox.SessionStatus{SessionRef: task.session.Ref(), Terminal: task.session.Terminal(), Running: false, SupportsInput: false, UpdatedAt: tm.runtime.now()}
	task.emitOutputTerminalLocked(taskapi.StateUnknownOutcome, status, false)
	snapshot := task.snapshotLocked(status)
	task.mu.Unlock()
	return snapshot, nil
}
