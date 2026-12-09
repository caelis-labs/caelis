package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

func commandCancelPhase(phase string) bool {
	switch strings.TrimSpace(phase) {
	case commandPhaseCancelClaimed, commandPhaseCancelUnknown, commandPhaseCancelApplied:
		return true
	default:
		return false
	}
}

func commandUnknownWhileRunningPhase(phase string) bool {
	return strings.TrimSpace(phase) == commandPhaseUnknown ||
		strings.TrimSpace(phase) == commandPhaseEffectClaimed || commandCancelPhase(phase)
}

func (tm *taskRuntime) cancelCommandClaimed(ctx context.Context, task *commandTask) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, fmt.Errorf("command Task is required")
	}
	if task.commandOutcomeUnattached() {
		return task.snapshotWithoutSession(tm.runtime.now()), nil
	}
	task.mu.Lock()
	running := task.running
	phase := taskStringValue(task.metadata["command_phase"])
	if phase == commandPhaseWaitingApproval && !taskapi.IsTerminalState(task.state) {
		work := task.continuation
		task.mu.Unlock()
		if work != nil {
			work.revoke(context.Canceled)
		}
		err := tm.finishUnstartedCommandClaimed(ctx, task, taskapi.StateCancelled, "approval_cancelled", "command cancelled before execution")
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	if !running {
		task.mu.Unlock()
		return tm.snapshotExistingCommand(ctx, task, 0)
	}
	task.mu.Unlock()
	switch phase {
	case commandPhaseCancelClaimed:
		return tm.executeClaimedCommandCancel(ctx, task)
	case commandPhaseCancelUnknown:
		return tm.reconcileCommandCancel(ctx, task, false)
	case commandPhaseCancelApplied:
		return tm.reconcileCommandCancel(ctx, task, true)
	}
	if _, err := tm.persistCommandCancelPhase(ctx, task, commandPhaseCancelClaimed,
		"command cancellation was claimed; external effect outcome is not yet known"); err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	return tm.executeClaimedCommandCancel(ctx, task)
}

func (tm *taskRuntime) executeClaimedCommandCancel(ctx context.Context, task *commandTask) (taskapi.Snapshot, error) {
	if task == nil || task.session == nil {
		return task.snapshotWithoutSession(tm.runtime.now()), errors.New("claimed command cancellation has no live Session")
	}
	if err := task.session.Terminate(ctx); err != nil {
		status, statusErr := task.session.Status(context.WithoutCancel(ctx))
		if statusErr == nil && !status.Running {
			return tm.reconcileCommandStatus(context.WithoutCancel(ctx), task, status)
		}
		snapshot, persistErr := tm.persistCommandCancelPhase(context.WithoutCancel(ctx), task, commandPhaseCancelUnknown,
			"command cancellation outcome could not be confirmed")
		if errors.Is(err, sandbox.ErrSessionExitPending) {
			tm.observePendingCommandCancel(ctx, task)
			if statusErr == nil {
				return snapshot, persistErr
			}
		}
		return snapshot, errors.Join(err, statusErr, persistErr)
	}
	if _, err := tm.persistCommandCancelPhase(context.WithoutCancel(ctx), task, commandPhaseCancelApplied,
		"command cancellation effect completed; terminal status is pending"); err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	snapshot, err := tm.waitCommandCompletion(ctx, task, taskCancelWait)
	if snapshot.Running {
		tm.observePendingCommandCancel(ctx, task)
	}
	return snapshot, err
}

// observePendingCommandCancel waits on the original backend without keeping a
// mutation claim or depending on the cancellation caller to poll. It never
// repeats Terminate. Only a settled producer can finalize the original Task.
func (tm *taskRuntime) observePendingCommandCancel(ctx context.Context, task *commandTask) {
	task.mu.Lock()
	if task.cancelObserver {
		task.mu.Unlock()
		return
	}
	task.cancelObserver = true
	task.mu.Unlock()
	go func() {
		defer func() {
			task.mu.Lock()
			task.cancelObserver = false
			task.mu.Unlock()
		}()
		watch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for watch.Err() == nil && tm.liveCommandTask(task) {
			status, err := task.session.Status(watch)
			if err == nil && !status.Running {
				release, err := tm.waitForTaskOperationClaim(watch, task.sessionRef, task.ref.TaskID)
				if err != nil {
					return
				}
				if tm.liveCommandTask(task) {
					_, err = tm.reconcileCommandStatus(watch, task, status)
				}
				release()
				if err == nil {
					return
				}
			}
			select {
			case <-watch.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (tm *taskRuntime) liveCommandTask(task *commandTask) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.tasks[task.ref.TaskID] == task
}

func (tm *taskRuntime) reconcileCommandCancel(ctx context.Context, task *commandTask, wait bool) (taskapi.Snapshot, error) {
	if task == nil || task.session == nil {
		return task.snapshotWithoutSession(tm.runtime.now()), errors.New("command cancellation outcome has no live Session")
	}
	if wait {
		return tm.waitCommandCompletion(ctx, task, taskCancelWait)
	}
	status, err := task.session.Status(ctx)
	if err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	if !status.Running {
		return tm.reconcileCommandStatus(ctx, task, status)
	}
	task.mu.Lock()
	snapshot := task.snapshotLocked(status)
	task.mu.Unlock()
	return snapshot, nil
}

func (tm *taskRuntime) persistCommandCancelPhase(ctx context.Context, task *commandTask, phase, reason string) (taskapi.Snapshot, error) {
	if task == nil {
		return taskapi.Snapshot{}, errors.New("command Task is required")
	}
	task.mu.Lock()
	entry := task.entrySnapshot(tm.runtime.now())
	task.mu.Unlock()
	entry.Metadata = session.CloneState(entry.Metadata)
	if entry.Running {
		entry.State = taskapi.StateRunning
		entry.Metadata["state"] = string(entry.State)
	}
	entry.SupportsInput = false
	entry.Metadata["command_phase"] = phase
	entry.Result = map[string]any{"state": string(entry.State), "error": strings.TrimSpace(reason)}
	if err := tm.persistTaskEntry(ctx, entry); err != nil {
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	applyCommandEntry(task, entry)
	return task.snapshotWithoutSession(tm.runtime.now()), nil
}
