package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

type subagentCompletion struct {
	ctx      context.Context
	result   taskapi.DelegationResult
	turnSeq  int64
	activity *childTaskActivity
	// observedTerminal forces the Task write that advances an activity cursor
	// even when Spawn already returned the same terminal generation.
	observedTerminal bool

	task          *subagentTask
	initialized   bool
	taskPersisted bool
	done          chan struct{}
	acknowledge   sync.Once
}

const subagentCompletionNoticeTimeout = 5 * time.Second

func (completion *subagentCompletion) acknowledgeDurable() {
	if completion == nil {
		return
	}
	completion.acknowledge.Do(func() {
		close(completion.done)
	})
}

// subagentCompletionSink binds producer authority to one Task turn. The
// producer cannot redirect completion by changing Result.TaskID.
type subagentCompletionSink struct {
	runtime          *taskRuntime
	ctx              context.Context
	taskID           string
	turnSeq          int64
	observedTerminal bool
	activity         *childTaskActivity
}

func newSubagentCompletionSink(ctx context.Context, runtime *taskRuntime, taskID string, turnSeq int64) subagentCompletionSink {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = session.ContextWithControlMutation(
		context.WithoutCancel(ctx),
		session.ControlMutationPurposeSubagentCompletion,
	)
	return subagentCompletionSink{
		runtime: runtime,
		ctx:     ctx,
		taskID:  strings.TrimSpace(taskID),
		turnSeq: max(turnSeq, 1),
	}
}

func (sink subagentCompletionSink) PublishSubagentCompletion(result taskapi.DelegationResult) {
	done := sink.enqueue(result)
	if done != nil {
		<-done
		_ = sink.activity.awaitPersistence(sink.ctx)
	}
}

func (sink subagentCompletionSink) enqueue(result taskapi.DelegationResult) <-chan struct{} {
	if sink.runtime == nil || sink.taskID == "" {
		return nil
	}
	result = taskapi.CloneDelegationResult(result)
	if !taskapi.IsTerminalState(result.State) {
		return nil
	}
	result.TaskID = sink.taskID
	result.Running = false
	result.Yielded = false
	sink.activity.sealUsage()
	return sink.runtime.enqueueSubagentCompletion(&subagentCompletion{
		ctx:              sink.ctx,
		result:           result,
		turnSeq:          sink.turnSeq,
		observedTerminal: sink.observedTerminal,
		activity:         sink.activity,
		done:             make(chan struct{}),
	})
}

func (tm *taskRuntime) enqueueSubagentCompletion(completion *subagentCompletion) <-chan struct{} {
	if tm == nil || completion == nil {
		return nil
	}
	taskID := strings.TrimSpace(completion.result.TaskID)
	if taskID == "" {
		completion.acknowledgeDurable()
		return completion.done
	}
	unlock := tm.lockSubagentSlot(taskID, false)
	task := tm.subagents[taskID]
	current, exists := tm.completions[taskID]
	switch {
	case !exists || completion.turnSeq > current.turnSeq:
		if current != nil {
			current.acknowledgeDurable()
		}
		completion.task = task
		tm.completions[taskID] = completion
	case completion.turnSeq == current.turnSeq:
		completion.acknowledgeDurable()
		completion = current
	default:
		completion.acknowledgeDurable()
		unlock()
		return completion.done
	}
	ready := false
	discard := false
	if task != nil {
		ready = task.completionReady
		discard = spawnPhaseOfTask(task) == spawnPhaseCompensated
	}
	if discard {
		delete(tm.completions, taskID)
		unlock()
		completion.acknowledgeDurable()
		return completion.done
	}
	unlock()
	if ready {
		tm.kickSubagentCompletion(taskID)
	}
	return completion.done
}

// discardSubagentCompletion releases a producer completion that raced a
// compensated Spawn. Once cancellation is durably recorded, the child no
// longer owns Task terminal state for that failed Spawn attempt.
func (tm *taskRuntime) discardSubagentCompletion(taskID string) {
	if tm == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	tm.mu.Lock()
	completion := tm.completions[taskID]
	delete(tm.completions, taskID)
	tm.mu.Unlock()
	if completion != nil {
		completion.acknowledgeDurable()
	}
}

// kickSubagentCompletion serializes a producer terminal with Task control
// without changing Task read/wait behavior. Spawn installation and active Task
// controls leave the completion queued; their release edges call this again.
func (tm *taskRuntime) kickSubagentCompletion(taskID string) {
	if tm == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	unlock := tm.lockSubagentSlot(taskID, true)
	completion, operationKey := tm.startSubagentCompletionLocked(taskID)
	unlock()
	if completion != nil {
		go tm.applySubagentCompletion(completion, operationKey)
	}
}

// startSubagentCompletionLocked atomically transfers the Task operation slot
// to an already-enqueued producer completion. Callers hold lockSubagentSlot.
func (tm *taskRuntime) startSubagentCompletionLocked(taskID string) (*subagentCompletion, string) {
	completion := tm.completions[taskID]
	if completion == nil {
		return nil, ""
	}
	if _, applying := tm.completionApplying[taskID]; applying {
		return nil, ""
	}
	task := tm.subagents[taskID]
	if task == nil {
		task = completion.task
	}
	if task == nil {
		return nil, ""
	}
	operationKey := taskOperationKey(task.sessionRef, taskID)
	if _, active := tm.operations[operationKey]; active {
		return nil, ""
	}
	ready := task.completionReady
	turnSeq := task.turnSeq
	wrongActivity := completion.activity != nil && turnSeq == completion.turnSeq && task.activityID != completion.activity.activityID
	if turnSeq > completion.turnSeq || wrongActivity {
		delete(tm.completions, taskID)
		completion.acknowledgeDurable()
		return nil, ""
	}
	if !ready || turnSeq < completion.turnSeq && completion.activity == nil {
		return nil, ""
	}
	completion.task = task
	tm.operations[operationKey] = struct{}{}
	tm.completionApplying[taskID] = struct{}{}
	return completion, operationKey
}

func (tm *taskRuntime) applySubagentCompletion(completion *subagentCompletion, operationKey string) {
	err := tm.persistSubagentCompletion(completion)
	if err != nil {
		var conflict *taskapi.RevisionConflictError
		if errors.As(err, &conflict) {
			tm.refreshSubagentCompletionTask(completion)
		}
	}

	taskID := strings.TrimSpace(completion.result.TaskID)
	unlock := tm.lockSubagentSlot(taskID, true)
	current := tm.completions[taskID]
	if err != nil && current == completion {
		// Retain the Task operation claim across persistence retries. Releasing
		// it while the endpoint terminal waits for this acknowledgement would
		// let a new Task control operation enter the runner and form a lock
		// cycle with the pending completion.
		unlock()
		time.AfterFunc(50*time.Millisecond, func() {
			tm.applySubagentCompletion(completion, operationKey)
		})
		return
	}
	tm.releaseTaskOperationLocked(operationKey)
	delete(tm.completionApplying, taskID)
	if err == nil && current == completion {
		delete(tm.completions, taskID)
	}
	next, nextOperationKey := tm.startSubagentCompletionLocked(taskID)
	unlock()

	if err == nil {
		completion.acknowledgeDurable()
		tm.publishSubagentCompletionNoticeAsync(completion)
	}
	if next != nil {
		go tm.applySubagentCompletion(next, nextOperationKey)
	}
}

// persistSubagentCompletion owns the producer completion transaction. It keeps
// Task persistence separate from the sidecar final/checkpoint so a failure in
// either phase retries exactly the unfinished phase without reopening Task wait
// as a lifecycle trigger.
func (tm *taskRuntime) persistSubagentCompletion(completion *subagentCompletion) error {
	if tm == nil || completion == nil || completion.task == nil {
		return errors.New("subagent completion Task is unavailable")
	}
	task := completion.task
	task.mu.Lock()
	if completion.activity != nil && !completion.activity.openLocked(task) {
		task.mu.Unlock()
		return nil
	}
	if task.turnSeq != completion.turnSeq {
		task.mu.Unlock()
		return nil
	}
	pendingUsage := (*taskapi.ContextUsageRecord)(nil)
	if completion.activity != nil {
		pendingUsage = completion.activity.peekUsage()
	}
	if !completion.initialized {
		completion.initialized = true
		// A terminal Task observed before this completion already crossed its
		// durable mutation boundary under the serialized Task operation claim.
		completion.taskPersisted = !task.running && !completion.observedTerminal && pendingUsage == nil
	}
	if pendingUsage != nil && !reflect.DeepEqual(task.contextUsage, pendingUsage) {
		task.contextUsage = pendingUsage
		completion.taskPersisted = false
	}
	if !completion.taskPersisted {
		if task.running {
			task.applyResult(completion.result)
		} else if completion.observedTerminal {
			task.applyResult(completion.result)
		}
		entry := task.entrySnapshot(tm.runtime.now())
		task.mu.Unlock()
		if err := tm.persistTaskEntry(completion.ctx, entry); err != nil {
			return err
		}
		completion.taskPersisted = true
	} else {
		task.mu.Unlock()
	}

	if completion.activity != nil {
		completion.activity.settled.Store(true)
	}
	if err := tm.appendSideSubagentFinalEvent(completion.ctx, task); err != nil {
		return err
	}
	snapshot := task.snapshot()
	if !snapshot.Running && snapshot.State != taskapi.StateCompleted {
		_ = tm.updateSubagentParticipant(completion.ctx, task, "updated")
	}
	return nil
}

// publishSubagentCompletionNoticeAsync keeps the optional parent hint outside
// the producer's durable Task/sidecar completion boundary. It submits once to
// the exact active parent run; this bounded best-effort attempt is neither
// queued nor retried and never delays or reopens authoritative completion.
func (tm *taskRuntime) publishSubagentCompletionNoticeAsync(completion *subagentCompletion) {
	if tm == nil || tm.runtime == nil || completion == nil || completion.task == nil {
		return
	}
	ref, submission, ok := subagentCompletionNotice(completion.task, completion.result)
	if !ok {
		return
	}
	active := tm.runtime.activeRunForSession(ref)
	if active.handle == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(completion.ctx), subagentCompletionNoticeTimeout)
	go func() {
		defer cancel()
		r := tm.runtime
		release, err := r.participantOrder.acquire(ctx, ref)
		if err != nil {
			return
		}
		defer release()
		current, err := r.sessions.Session(ctx, ref)
		if err != nil {
			return
		}
		binding, attached := participantBinding(current, submission.Actor.ID)
		if !attached || binding.DelegationID != completion.result.TaskID {
			return
		}
		_ = r.awaitParticipantInput(ctx, ref, release, []session.ParticipantBinding{binding}, "", func(ctx context.Context) error {
			return active.handle.submitRuntimeModelContext(ctx, submission)
		})
	}()
}

func subagentCompletionNotice(task *subagentTask, result taskapi.DelegationResult) (session.SessionRef, agent.Submission, bool) {
	if task == nil {
		return session.SessionRef{}, agent.Submission{}, false
	}
	task.mu.Lock()
	ref := session.NormalizeSessionRef(task.sessionRef)
	handle := strings.TrimSpace(task.handle)
	if handle == "" {
		task.mu.Unlock()
		return session.SessionRef{}, agent.Submission{}, false
	}
	role := subagentParticipantRole(task)
	agentID := strings.TrimSpace(task.anchor.AgentID)
	task.mu.Unlock()

	state := strings.TrimSpace(string(result.State))
	text := fmt.Sprintf("Participant @%s is %s.", strings.TrimPrefix(handle, "@"), state)
	if result.State == taskapi.StateCancelled || result.State == taskapi.StateInterrupted {
		text = fmt.Sprintf("Participant @%s is interrupted.", strings.TrimPrefix(handle, "@"))
	}
	return ref, agent.Submission{
		Kind: runtimeinput.ModelContext, Text: text,
		Actor: session.ActorRef{
			Kind: session.ActorKindParticipant, ID: agentID,
			Name: "@" + strings.TrimPrefix(handle, "@"), Role: string(role),
		},
	}, true
}

// refreshSubagentCompletionTask reloads only after a CAS conflict. Ordinary
// persistence and sidecar-final failures retain the in-memory terminal result,
// which may be intentionally absent from the canonical Task index.
func (tm *taskRuntime) refreshSubagentCompletionTask(completion *subagentCompletion) {
	if tm == nil || tm.store == nil || completion == nil {
		return
	}
	taskID := strings.TrimSpace(completion.result.TaskID)
	entry, err := tm.store.Get(context.WithoutCancel(completion.ctx), taskID)
	if err != nil || entry == nil || entry.Kind != taskapi.KindSubagent {
		return
	}
	durable := tm.rehydrateSubagentTask(entry)
	if durable == nil {
		return
	}
	turnSeq := durable.turnSeq
	wrongActivity := completion.activity != nil && turnSeq == completion.turnSeq && durable.activityID != completion.activity.activityID
	task := completion.task
	rebase := task != nil && !wrongActivity && (turnSeq < completion.turnSeq || turnSeq == completion.turnSeq && completion.observedTerminal)
	// The operation claim fences this writer. A newer completion can still
	// supersede it. Prepare the merge privately and publish only after the
	// registry confirms that the original completion is still current.
	var metadata map[string]any
	if rebase {
		task.activityApplyMu.Lock()
		defer task.activityApplyMu.Unlock()
		task.mu.Lock()
		defer task.mu.Unlock()
		metadata = task.rebasedMetadataLocked(entry)
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.completions[taskID] != completion {
		return
	}
	switch {
	case turnSeq > completion.turnSeq || wrongActivity:
		tm.subagents[taskID] = durable
		delete(tm.completions, taskID)
		completion.acknowledgeDurable()
	case rebase:
		task.metadata = metadata
		task.revision = entry.Revision
		completion.taskPersisted = false
		tm.subagents[taskID] = task
	case turnSeq == completion.turnSeq:
		completion.task = durable
		completion.taskPersisted = !durable.running && !completion.observedTerminal
		tm.subagents[taskID] = durable
	}
}
