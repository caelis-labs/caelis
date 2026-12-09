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
	task.mu.Lock()
	dispatched := task.cancelDispatched
	task.cancelDispatched = true
	task.mu.Unlock()
	if dispatched {
		return tm.reconcileCommandCancel(ctx, task, false)
	}
	if err := task.session.Terminate(ctx); err != nil {
		status, statusErr := task.session.Status(context.WithoutCancel(ctx))
		if statusErr == nil && !status.Running {
			snapshot, settleErr := tm.reconcileCommandStatus(context.WithoutCancel(ctx), task, status)
			if settleErr != nil {
				tm.observePendingCommandCancel(ctx, task)
			}
			return snapshot, settleErr
		}
		snapshot, persistErr := tm.persistCommandCancelPhase(context.WithoutCancel(ctx), task, commandPhaseCancelUnknown,
			"command cancellation outcome could not be confirmed")
		tm.observePendingCommandCancel(ctx, task)
		if errors.Is(err, sandbox.ErrSessionExitPending) && statusErr == nil {
			return snapshot, persistErr
		}
		return snapshot, errors.Join(err, statusErr, persistErr)
	}
	if _, err := tm.persistCommandCancelPhase(context.WithoutCancel(ctx), task, commandPhaseCancelApplied,
		"command cancellation effect completed; terminal status is pending"); err != nil {
		tm.observePendingCommandCancel(ctx, task)
		return task.snapshotWithoutSession(tm.runtime.now()), err
	}
	snapshot, err := tm.waitCommandCompletion(ctx, task, taskCancelWait)
	if snapshot.Running || err != nil {
		tm.observePendingCommandCancel(ctx, task)
	}
	return snapshot, err
}

// observePendingCommandCancel keeps the exit observation with the original
// in-memory command even if the caller leaves after dispatching Terminate.
// The backend's Wait owns the exit signal. The Task claim is held only while
// recording the settled result, never while waiting for exit.
func (tm *taskRuntime) observePendingCommandCancel(ctx context.Context, task *commandTask) {
	task.mu.Lock()
	if task.stopCancelObserver != nil {
		task.mu.Unlock()
		return
	}
	watch, stop := context.WithCancel(context.WithoutCancel(ctx))
	task.stopCancelObserver = stop
	command := task.session
	sessionRef := task.sessionRef
	taskID := task.ref.TaskID
	task.mu.Unlock()
	go func() {
		defer stop()
		// Wait accepts a finite interval, not an infinite sentinel. An
		// interval expiring does not end observation of the live command.
		var settled bool
		var status sandbox.SessionStatus
		for watch.Err() == nil && tm.liveCommandTask(taskID, task) {
			if !settled {
				var err error
				status, err = command.Wait(watch, time.Hour)
				settled = err == nil && !status.Running
			}
			if settled {
				release, err := tm.waitForTaskOperationClaim(watch, sessionRef, taskID)
				if err != nil {
					return
				}
				if tm.liveCommandTask(taskID, task) {
					_, err = tm.reconcileCommandStatus(watch, task, status)
				}
				release()
				if err == nil {
					return
				}
			}
			// Avoid spinning if a backend returns early, or if a durable
			// terminal write temporarily fails. Retry observation only.
			timer := time.NewTimer(time.Second)
			select {
			case <-watch.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func (tm *taskRuntime) liveCommandTask(taskID string, task *commandTask) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.tasks[taskID] == task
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
