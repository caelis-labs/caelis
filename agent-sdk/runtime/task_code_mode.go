package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
)

type codeModeProducerLifetimeKey struct{}
type codeModeTask struct {
	mu         sync.Mutex
	entry      *taskapi.Entry
	sessionRef session.SessionRef
	handle     string
	done       chan struct{}
	cancel     context.CancelFunc
	result     tool.Result
	err        error
	persistErr error
	// modelOutputCursor records the selected result observed by the model.
	modelOutputCursor int64
	observer          taskapi.OutputObserver
}

func (t runtimeCodeModeTool) RuntimeTaskResultSource(toolbinding.Token) bool { return true }

func (tm *taskRuntime) startCodeMode(ctx context.Context, owner runtimeCodeModeTool, call tool.Call, source codemode.Source, limits codemode.Limits) (tool.Result, error) {
	started := false
	defer func() {
		if !started {
			owner.execution.release()
		}
	}()
	var args struct {
		Yield *int `json:"yield_time_ms"`
	}
	if err := json.Unmarshal(call.Input, &args); err != nil {
		return tool.Result{}, err
	}
	yield := defaultCommandYield
	if args.Yield != nil {
		if *args.Yield < 0 || *args.Yield > int(taskWaitMaxYield/time.Millisecond) {
			return tool.Result{}, tool.NewError(tool.ErrorCodeInvalidInput, "yield_time_ms must be between 0 and 60000")
		}
		yield = time.Duration(*args.Yield) * time.Millisecond
	}
	execution := tool.InvocationFromContext(ctx)
	taskID, err := taskIDForOperation(owner.ref, "code-mode/"+execution.TurnID+"/"+execution.ItemID+"/"+call.ID)
	if err != nil {
		return tool.Result{}, err
	}
	release, err := tm.waitForTaskOperationClaim(ctx, owner.ref, taskID)
	if err != nil {
		return tool.Result{}, err
	}
	if tm.store != nil {
		if _, ok := tm.store.(taskapi.CASStore); !ok {
			release()
			return tool.Result{}, errors.New("durable js_exec requires task.CASStore")
		}
		if existing, getErr := tm.store.Get(ctx, taskID); getErr == nil && existing != nil {
			release()
			return taskSnapshotToolResult(ctx, codeModeSnapshot(existing))
		}
	}
	handle, err := tm.reserveTaskHandle(ctx, owner.active, owner.ref, taskapi.KindCodeMode, "script", "")
	if err != nil {
		release()
		return tool.Result{}, err
	}
	now := tm.runtime.now()
	entry := &taskapi.Entry{TaskID: taskID, Handle: handle, Session: owner.ref, Kind: taskapi.KindCodeMode, Title: codemode.ToolName, State: taskapi.StateRunning, Running: true, SupportsCancel: true, CreatedAt: now, UpdatedAt: now, Spec: map[string]any{"parent_call": call.ID, "parent_tool": call.Name, "source_path": source.Path, "source_sha256": source.SHA256}, Metadata: map[string]any{"parent_call": call.ID, "parent_tool": call.Name, "turn_id": execution.TurnID, "code_mode_source": map[string]any{"path": source.Path, "sha256": source.SHA256, "code": source.Code}}}
	// This context is registered under the original Run producer owner. It must
	// outlive the foreground observation, not the original Run's authority.
	workCtx, _ := toolbinding.Observe(ctx)
	workCtx, cancel := context.WithCancel(workCtx)
	task := &codeModeTask{entry: entry, sessionRef: owner.ref, handle: handle, done: make(chan struct{}), cancel: cancel, observer: taskapi.NopOutputObserver()}
	if err = tm.persistTaskEntry(ctx, entry); err != nil {
		release()
		cancel()
		return tool.Result{}, err
	}
	if tm.runtime.taskOutput != nil {
		task.observer = tm.runtime.taskOutput.BindTaskOutput(workCtx, taskapi.OutputBinding{SessionID: owner.ref.SessionID, TaskID: taskID, Kind: taskapi.KindCodeMode, StartsAtTaskOrigin: true})
	}
	tm.mu.Lock()
	if tm.codeTasks == nil {
		tm.codeTasks = map[string]*codeModeTask{}
	}
	tm.codeTasks[taskID] = task
	tm.mu.Unlock()
	release()
	if transfer, ok := ctx.Value(codeModeProducerLifetimeKey{}).(func(<-chan struct{}, func() error)); ok {
		transfer(task.done, func() error { task.mu.Lock(); defer task.mu.Unlock(); return task.persistErr })
	}
	started = true
	go func() {
		result, executeErr := owner.execute(workCtx, call, source, limits)
		tm.finishCodeModeTask(workCtx, task, result, executeErr, owner.execution)
	}()
	timer := time.NewTimer(yield)
	defer timer.Stop()
	select {
	case <-task.done:
		task.mu.Lock()
		result, err := task.result, task.err
		task.modelOutputCursor = int64(len(taskStringValue(task.entry.Result["tool_result_json"])))
		snapshot := codeModeSnapshot(task.entry)
		snapshot.Metadata["model_output_cursor"] = task.modelOutputCursor
		o := toolbinding.Observed(ctx)
		o.TaskEvent = taskToolMeta(snapshot)
		observeScriptTask(ctx, snapshot, legacyScriptDisposition{})
		task.mu.Unlock()
		return result, err
	case <-timer.C:
		task.mu.Lock()
		snapshot := codeModeSnapshot(task.entry)
		task.mu.Unlock()
		return taskSnapshotToolResult(ctx, snapshot)
	case <-ctx.Done():
		cancel()
		<-task.done
		task.mu.Lock()
		result, err := task.result, task.err
		task.mu.Unlock()
		return result, errors.Join(err, ctx.Err())
	}
}

// The existing Task mutation claim serializes terminal CAS with canonical
// cursor checkpoints. Observations never hold this claim while waiting.
func (tm *taskRuntime) finishCodeModeTask(ctx context.Context, task *codeModeTask, result tool.Result, executeErr error, execution *codeModeExecution) {
	// Pre-execution failures have no VM settlement observation. Preserve that
	// failed completion on the same original Task result, without changing its
	// cumulative error or lifecycle outcome.
	o := toolbinding.Observed(ctx)
	if executeErr != nil && o.ScriptCompletion == "" {
		o.ScriptCompletion = "failed"
	}
	raw, marshalErr := json.Marshal(result)
	executeErr = errors.Join(executeErr, marshalErr)
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), approvalResolutionRecoveryTimeout)
	task.mu.Lock()
	taskID := task.entry.TaskID
	task.mu.Unlock()
	release, persistErr := tm.waitForTaskOperationClaim(cleanup, task.sessionRef, taskID)
	state := taskapi.StateUnknownOutcome
	if persistErr == nil {
		task.mu.Lock()
		next := taskapi.CloneEntry(task.entry)
		task.mu.Unlock()
		next.Running = false
		next.UpdatedAt = tm.runtime.now()
		next.State = taskapi.StateCompleted
		switch {
		case errorcode.Is(executeErr, errorcode.UnknownOutcome):
			next.State = taskapi.StateUnknownOutcome
		case ctx.Err() != nil:
			next.State = taskapi.StateCancelled
		case executeErr != nil:
			next.State = taskapi.StateFailed
		}
		if next.Metadata == nil {
			next.Metadata = map[string]any{}
		}
		if o.ScriptCompletion != "" {
			next.Metadata[codemode.MetadataScriptCompletion] = o.ScriptCompletion
		}
		next.Result = map[string]any{"tool_result_json": string(raw)}
		if executeErr != nil && !tool.HasFailedReply(executeErr) {
			next.Result["error"] = executeErr.Error()
		}
		persistErr = tm.persistTaskEntry(cleanup, next)
		if persistErr == nil {
			task.mu.Lock()
			task.entry = next
			task.mu.Unlock()
			state = next.State
		}
	}
	stop()
	if persistErr != nil {
		// Keep the last committed entry authoritative. Report producer closure and
		// failed durability without publishing an uncommitted completed snapshot.
		result.Content = append(result.Content, tool.Text("script terminal status could not be persisted; preserve original receipts and do not replay effects: "+persistErr.Error()))
		raw, _ = json.Marshal(result)
	}
	task.mu.Lock()
	task.result = result
	task.err = errors.Join(executeErr, persistErr)
	task.persistErr = persistErr
	observer := task.observer
	task.mu.Unlock()
	if release != nil {
		release()
	}
	_ = observer.ObserveTaskOutput(context.WithoutCancel(ctx), taskapi.OutputEvent{Text: string(raw), State: string(state), Closed: true, ProducerClosed: true, ScriptCompletion: o.ScriptCompletion})
	task.cancel()
	execution.release()
	close(task.done)
	// The cursor may have been checkpointed while the observer closed.
	if persistErr == nil && tm.store != nil {
		task.mu.Lock()
		committed := task.entry
		task.mu.Unlock()
		tm.releaseDeliveredScript(committed)
	}
}

func codeModeSnapshot(entry *taskapi.Entry) taskapi.Snapshot {
	return taskapi.Snapshot{Ref: taskapi.Ref{TaskID: entry.TaskID, SessionID: entry.Session.SessionID}, Handle: entry.Handle, Revision: entry.Revision, Kind: entry.Kind, Title: entry.Title, State: entry.State, Running: entry.Running, SupportsCancel: entry.Running, CreatedAt: entry.CreatedAt, UpdatedAt: entry.UpdatedAt, Result: session.CloneState(entry.Result), Metadata: session.CloneState(entry.Metadata)}
}

func (t *codeModeTask) Read(_ context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	return t.snapshot(req, false)
}

func (t *codeModeTask) snapshot(req taskapi.ControlRequest, statusOnly bool) (taskapi.Snapshot, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	snapshot := codeModeSnapshot(t.entry)
	modelObserver := req.Source == "agent_tool" && req.Principal == session.ActorKindTool
	if statusOnly && modelObserver {
		// The model cancel only reports status. Leave the selected result
		// available for a subsequent wait.
		delete(snapshot.Result, "tool_result_json")
	}
	if statusOnly || t.persistErr != nil {
		return snapshot, t.persistErr
	}
	if modelObserver {
		raw := taskStringValue(snapshot.Result["tool_result_json"])
		if t.modelOutputCursor >= int64(len(raw)) {
			delete(snapshot.Result, "tool_result_json")
		} else {
			t.modelOutputCursor = int64(len(raw))
		}
		if snapshot.Metadata == nil {
			snapshot.Metadata = map[string]any{}
		}
		snapshot.Metadata["output_cursor"] = t.modelOutputCursor
		snapshot.Metadata["model_output_cursor"] = t.modelOutputCursor
	}
	return snapshot, nil
}
func (t *codeModeTask) Wait(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	timer := time.NewTimer(max(req.Yield, 0))
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
	case <-ctx.Done():
		return taskapi.Snapshot{}, ctx.Err()
	}
	return t.Read(ctx, req)
}
func (t *codeModeTask) Write(context.Context, taskapi.ControlRequest) (taskapi.Snapshot, error) {
	return taskapi.Snapshot{}, tool.NewError(errorcode.Unsupported, "js_exec Tasks do not accept input; wait/cancel the original handle")
}
func (t *codeModeTask) Cancel(ctx context.Context, req taskapi.ControlRequest) (taskapi.Snapshot, error) {
	t.cancel()
	select {
	case <-t.done:
	case <-ctx.Done():
		return taskapi.Snapshot{}, ctx.Err()
	}
	return t.snapshot(req, true)
}

func (tm *taskRuntime) codeModeTarget(ctx context.Context, ref session.SessionRef, id string) (taskControlTarget, error) {
	tm.mu.RLock()
	task := tm.codeTasks[id]
	tm.mu.RUnlock()
	if task != nil && task.sessionRef.SessionID == ref.SessionID {
		return task, nil
	}
	if tm.store == nil {
		return nil, fmt.Errorf("script Task is unavailable")
	}
	// A cache miss may race another observer's cursor commit and removal.
	// Serialize only the reload, never a wait for a running producer.
	release, err := tm.waitForTaskOperationClaim(ctx, ref, id)
	if err != nil {
		return nil, err
	}
	defer release()
	tm.mu.RLock()
	task = tm.codeTasks[id]
	tm.mu.RUnlock()
	if task != nil && task.sessionRef.SessionID == ref.SessionID {
		return task, nil
	}
	entry, err := tm.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if entry == nil || entry.Session.SessionID != ref.SessionID || entry.Kind != taskapi.KindCodeMode {
		return nil, fmt.Errorf("script Task is unavailable")
	}
	// Recovery preserves records and receipts. It never recreates a worker/stack.
	if entry.Running {
		return nil, tool.NewError(errorcode.FailedPrecondition, "original Run producer is unavailable; script will not be replayed")
	}
	done := make(chan struct{})
	close(done)
	task = &codeModeTask{entry: entry, sessionRef: ref, handle: entry.Handle, done: done, cancel: func() {}, observer: taskapi.NopOutputObserver()}
	task.modelOutputCursor, _ = taskInt64Value(entry.Metadata["model_output_cursor"])
	if scriptOutputDelivered(entry) {
		return task, nil
	}
	tm.mu.Lock()
	if tm.codeTasks == nil {
		tm.codeTasks = map[string]*codeModeTask{}
	}
	tm.codeTasks[id] = task
	tm.mu.Unlock()
	return task, nil
}

// Canonical delivery advances the existing Task frontier without replacing its
// original selected result or producer state with an observation envelope.
func (tm *taskRuntime) syncCanonicalCodeModeCursor(ctx context.Context, ref session.SessionRef, event *session.Event) error {
	section := taskRuntimeMetaReadSection(event.Meta, "task")
	id := taskStringValue(section["task_id"])
	cursor, ok := taskInt64Value(section["model_output_cursor"])
	if !ok || cursor < 0 {
		return nil
	}
	return tm.syncCodeModeCursor(ctx, ref, id, cursor)
}

func (tm *taskRuntime) syncCodeModeCursor(ctx context.Context, ref session.SessionRef, id string, cursor int64) error {
	if cursor < 0 || tm.store == nil {
		return nil
	}
	release, err := tm.waitForTaskOperationClaim(ctx, ref, id)
	if err != nil {
		return err
	}
	defer release()
	entry, err := tm.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if !storedTaskEntryMatches(entry, ref, taskapi.KindCodeMode) {
		return nil
	}
	previous, _ := taskInt64Value(entry.Metadata["model_output_cursor"])
	if cursor > previous {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["model_output_cursor"] = cursor
		if err := tm.persistTaskEntry(ctx, entry); err != nil {
			return err
		}
	}
	tm.releaseDeliveredScript(entry)
	return nil
}

func scriptOutputDelivered(entry *taskapi.Entry) bool {
	if entry == nil || entry.Running || !taskapi.IsTerminalState(entry.State) {
		return false
	}
	cursor, _ := taskInt64Value(entry.Metadata["model_output_cursor"])
	size := len(taskStringValue(entry.Result["tool_result_json"]))
	return size > 0 && cursor >= int64(size)
}

// A closed producer and its committed observation frontier are both required.
// Existing waiters keep their pointer. Future reads use the durable receipt
// without retaining the producer context or returning its result twice.
func (tm *taskRuntime) releaseDeliveredScript(entry *taskapi.Entry) {
	if !scriptOutputDelivered(entry) {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	task := tm.codeTasks[entry.TaskID]
	if task != nil && task.sessionRef.SessionID == entry.Session.SessionID {
		select {
		case <-task.done:
			delete(tm.codeTasks, entry.TaskID)
		default:
		}
	}
}
