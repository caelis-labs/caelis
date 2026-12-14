package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

type taskControlTarget interface {
	Wait(context.Context, taskapi.ControlRequest) (taskapi.Snapshot, error)
	Read(context.Context, taskapi.ControlRequest) (taskapi.Snapshot, error)
	Write(context.Context, taskapi.ControlRequest) (taskapi.Snapshot, error)
	Cancel(context.Context, taskapi.ControlRequest) (taskapi.Snapshot, error)
}

type taskControlIdentity struct {
	taskID string
	kind   taskapi.Kind
}

type taskControlAccess uint8

const (
	taskControlObserve taskControlAccess = iota
	taskControlWait
	taskControlExclusive
	taskControlCancel
)

func (tm *taskRuntime) control(ctx context.Context, ref session.SessionRef, req taskapi.ControlRequest, access taskControlAccess, fn func(taskControlTarget, taskapi.ControlRequest) (taskapi.Snapshot, error)) (taskapi.Snapshot, error) {
	req = normalizeTaskControlRequest(req)
	if err := validateTaskControlPrincipal(req.Principal); err != nil {
		return taskapi.Snapshot{}, err
	}
	identity, err := tm.resolveControlIdentity(ctx, ref, req.TaskID)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	// Script cancellation joins its producer; only that producer and cursor
	// checkpoints mutate the entry. Never hold the mutation claim during a join.
	if identity.kind == taskapi.KindCodeMode && access != taskControlExclusive {
		target, err := tm.codeModeTarget(ctx, ref, identity.taskID)
		if err != nil {
			return taskapi.Snapshot{}, err
		}
		return fn(target, req)
	}
	// Command waits take short claims only for applying observations. Holding a
	// claim during the wait would prevent other callers from controlling it.
	if access == taskControlWait && identity.kind == taskapi.KindCommand {
		task, err := tm.lookupCommand(ctx, ref, identity.taskID)
		if err != nil {
			return taskapi.Snapshot{}, err
		}
		return fn(commandControlTarget{runtime: tm, task: task}, req)
	}
	if access == taskControlCancel && identity.kind == taskapi.KindSubagent {
		return taskapi.Snapshot{}, errorcode.New(errorcode.Unsupported, "task cancel accepts command or script tasks")
	}
	// Subagent read/wait are observations, not lifecycle operations. They must
	// not contend with SendMessage or producer completion for the mutation
	// claim. Result application is fenced by the observed child Turn instead.
	if (access == taskControlObserve || access == taskControlWait) && identity.kind == taskapi.KindSubagent {
		task, err := tm.lookupSubagent(ctx, ref, identity.taskID)
		if err != nil {
			return taskapi.Snapshot{}, err
		}
		task.mu.Lock()
		pending := task.pendingInput
		task.mu.Unlock()
		if err := pending.awaitObservedStart(ctx); err != nil {
			return task.snapshot(), err
		}
		// A lifecycle CAS may have installed a newer canonical pointer.
		task, err = tm.lookupSubagent(ctx, ref, identity.taskID)
		if err != nil {
			return taskapi.Snapshot{}, err
		}
		return fn(subagentControlTarget{runtime: tm, task: task}, req)
	}
	var release func()
	var claimed bool
	release, claimed = tm.tryClaimSubagentOperation(ref, identity.taskID)
	if !claimed {
		return taskapi.Snapshot{}, fmt.Errorf("task already has an operation in progress")
	}
	defer release()
	// Reload after claim admission so a concurrent producer update wins before
	// the requested operation observes or mutates task state.
	target, err := tm.lookupControlTargetClaimed(ctx, ref, identity)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	return fn(target, req)
}

func (tm *taskRuntime) resolveControlIdentity(ctx context.Context, ref session.SessionRef, lookupID string) (taskControlIdentity, error) {
	lookupID = strings.TrimSpace(lookupID)
	ref = session.NormalizeSessionRef(ref)
	if lookupID == "" {
		return taskControlIdentity{}, fmt.Errorf("task id is required")
	}
	tm.mu.RLock()
	if command := tm.tasks[lookupID]; command != nil && strings.TrimSpace(command.sessionRef.SessionID) == strings.TrimSpace(ref.SessionID) {
		tm.mu.RUnlock()
		return taskControlIdentity{taskID: lookupID, kind: taskapi.KindCommand}, nil
	}
	if subagent := tm.subagents[lookupID]; subagent != nil && strings.TrimSpace(subagent.sessionRef.SessionID) == strings.TrimSpace(ref.SessionID) {
		tm.mu.RUnlock()
		return taskControlIdentity{taskID: lookupID, kind: taskapi.KindSubagent}, nil
	}
	if script := tm.codeTasks[lookupID]; script != nil && script.sessionRef.SessionID == ref.SessionID {
		tm.mu.RUnlock()
		return taskControlIdentity{taskID: lookupID, kind: taskapi.KindCodeMode}, nil
	}
	tm.mu.RUnlock()
	if tm.store == nil {
		return taskControlIdentity{}, fmt.Errorf("task is no longer available")
	}
	entry, err := tm.store.Get(ctx, lookupID)
	if err != nil || entry == nil || strings.TrimSpace(entry.Session.SessionID) != strings.TrimSpace(ref.SessionID) {
		return taskControlIdentity{}, fmt.Errorf("task is no longer available")
	}
	return taskControlIdentity{taskID: strings.TrimSpace(entry.TaskID), kind: entry.Kind}, nil
}

// resolveTaskHandle is the single user/model boundary that translates one
// Session-scoped public Handle into the TaskID consumed by Runtime internals.
// No low-level Task lookup may fall back between the two identity domains.
func (tm *taskRuntime) resolveTaskHandle(ctx context.Context, ref session.SessionRef, rawHandle string) (taskControlIdentity, error) {
	handle := taskapi.NormalizeHandle(rawHandle)
	ref = session.NormalizeSessionRef(ref)
	if handle == "" {
		return taskControlIdentity{}, fmt.Errorf("task handle is required")
	}
	tm.mu.RLock()
	var matched taskControlIdentity
	for taskID, command := range tm.tasks {
		if command == nil {
			continue
		}
		// Directory locking protects membership; approval refresh mutates the
		// command's public identity under the command lock.
		command.mu.Lock()
		matches := strings.TrimSpace(command.sessionRef.SessionID) == strings.TrimSpace(ref.SessionID) && taskapi.NormalizeHandle(command.handle) == handle
		command.mu.Unlock()
		if !matches {
			continue
		}
		matched = taskControlIdentity{taskID: taskID, kind: taskapi.KindCommand}
		break
	}
	for taskID, subagent := range tm.subagents {
		if subagent == nil || strings.TrimSpace(subagent.sessionRef.SessionID) != strings.TrimSpace(ref.SessionID) {
			continue
		}
		subagent.mu.Lock()
		matches := taskapi.NormalizeHandle(subagent.handle) == handle
		subagent.mu.Unlock()
		if !matches {
			continue
		}
		if matched.taskID != "" && matched.taskID != taskID {
			tm.mu.RUnlock()
			return taskControlIdentity{}, fmt.Errorf("task handle %q is ambiguous", handle)
		}
		matched = taskControlIdentity{taskID: taskID, kind: taskapi.KindSubagent}
	}
	for taskID, script := range tm.codeTasks {
		if script != nil && script.sessionRef.SessionID == ref.SessionID && taskapi.NormalizeHandle(script.handle) == handle {
			matched = taskControlIdentity{taskID: taskID, kind: taskapi.KindCodeMode}
			break
		}
	}
	tm.mu.RUnlock()
	if matched.taskID != "" {
		return matched, nil
	}
	if tm.store == nil {
		return taskControlIdentity{}, fmt.Errorf("task handle %q not found", handle)
	}
	entry, err := tm.store.GetSessionTaskByHandle(ctx, ref, handle)
	if err != nil || entry == nil || strings.TrimSpace(entry.Session.SessionID) != strings.TrimSpace(ref.SessionID) || taskapi.NormalizeHandle(entry.Handle) != handle {
		return taskControlIdentity{}, fmt.Errorf("task handle %q not found", handle)
	}
	return taskControlIdentity{taskID: strings.TrimSpace(entry.TaskID), kind: entry.Kind}, nil
}

func (tm *taskRuntime) lookupControlTargetClaimed(ctx context.Context, ref session.SessionRef, identity taskControlIdentity) (taskControlTarget, error) {
	switch identity.kind {
	case taskapi.KindCodeMode:
		return tm.codeModeTarget(ctx, ref, identity.taskID)
	case taskapi.KindCommand:
		task, err := tm.lookupCommandCanonical(ctx, ref, identity.taskID)
		if err != nil {
			return nil, err
		}
		return commandControlTarget{runtime: tm, task: task}, nil
	case taskapi.KindSubagent:
		task, err := tm.lookupSubagentCanonical(ctx, ref, identity.taskID)
		if err != nil {
			return nil, err
		}
		return subagentControlTarget{runtime: tm, task: task}, nil
	default:
		return nil, fmt.Errorf("task is no longer available")
	}
}

func normalizeTaskControlRequest(req taskapi.ControlRequest) taskapi.ControlRequest {
	return taskapi.ControlRequest{
		TaskID:        strings.TrimSpace(req.TaskID),
		Yield:         req.Yield,
		Input:         req.Input,
		AppendNewline: cloneBoolPointer(req.AppendNewline),
		Principal:     req.Principal,
		Source:        strings.TrimSpace(req.Source),
		Context:       session.CloneContextTransfer(req.Context),
	}
}

func cloneBoolPointer(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func validateTaskControlPrincipal(principal session.ActorKind) error {
	switch principal {
	case session.ActorKindUser, session.ActorKindController, session.ActorKindParticipant, session.ActorKindTool, session.ActorKindSystem:
		return nil
	default:
		return fmt.Errorf("unsupported control principal %q", principal)
	}
}

type commandControlTarget struct {
	runtime *taskRuntime
	task    *commandTask
}

func (t commandControlTarget) Wait(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	return t.runtime.waitCommandTask(ctx, t.task.sessionRef, t.task, req)
}

func (t commandControlTarget) Write(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	t.task.mu.Lock()
	cleanupPending := t.task.startCleanupErr != nil
	t.task.mu.Unlock()
	if cleanupPending {
		return taskapi.Snapshot{}, fmt.Errorf("command task %q does not accept stdin", t.task.handle)
	}
	if t.task.approvalWithoutSession() {
		return taskapi.Snapshot{}, fmt.Errorf("command task %q has not started and does not accept stdin", t.task.handle)
	}
	if t.task.commandOutcomeUnattached() {
		return t.task.snapshotWithoutSession(t.runtime.runtime.now()), nil
	}
	baseline, err := t.runtime.syncCommandStream(ctx, t.task)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	status, err := t.task.session.Status(ctx)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	if !status.SupportsInput {
		return taskapi.Snapshot{}, fmt.Errorf("command task %q does not accept stdin", t.task.handle)
	}
	input := normalizeTaskWriteInput(req.Input, req.AppendNewline, status.Terminal.Backend)
	if err := t.task.session.WriteInput(ctx, []byte(input)); err != nil {
		return taskapi.Snapshot{}, err
	}
	if err := t.runtime.observeCommandWriteOutput(ctx, t.task, baseline, req.Yield); err != nil {
		return taskapi.Snapshot{}, err
	}
	return t.runtime.snapshotObservedCommand(ctx, t.task)
}

func (t commandControlTarget) Read(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	if t.task.commandOutcomeUnattached() || t.task.approvalWithoutSession() {
		return t.task.snapshotWithoutSession(t.runtime.runtime.now()), nil
	}
	// A zero-yield wait is a Read. A rehydrated terminal is already final:
	// its synthetic process status cannot reconstruct an unknown exit.
	if _, completed := t.task.session.(completedTaskSession); completed {
		return t.runtime.snapshotExistingCommand(ctx, t.task, 0)
	}
	_, err := t.runtime.syncCommandStream(ctx, t.task)
	if err != nil {
		return taskapi.Snapshot{}, err
	}
	return t.runtime.snapshotObservedCommand(ctx, t.task)
}

func (t commandControlTarget) Cancel(ctx context.Context, _ taskapi.ControlRequest) (taskapi.Snapshot, error) {
	return t.runtime.cancelCommandClaimed(ctx, t.task)
}

type subagentControlTarget struct {
	runtime *taskRuntime
	task    *subagentTask
}

func (t subagentControlTarget) Wait(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	if err := t.runtime.authorizeSubagentControl(t.task, req.Principal, "wait"); err != nil {
		return taskapi.Snapshot{}, err
	}
	return t.runtime.waitSubagent(ctx, t.task, req.Yield)
}

func (t subagentControlTarget) Read(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	if err := t.runtime.authorizeSubagentControl(t.task, req.Principal, "read"); err != nil {
		return taskapi.Snapshot{}, err
	}
	// Subagent read is a non-blocking status observation. Unlike wait, it never
	// waits for the child to publish another update or advances cancellation.
	return t.runtime.observeSubagent(ctx, t.task)
}

func (t subagentControlTarget) Write(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	_ = ctx
	_ = req
	return taskapi.Snapshot{}, fmt.Errorf("task write accepts RunCommand tasks only; use SendMessage for subagent %q", t.task.handle)
}

func (t subagentControlTarget) Cancel(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	_ = ctx
	_ = req
	return taskapi.Snapshot{}, errorcode.New(errorcode.Unsupported, "task cancel accepts command or script tasks")
}
