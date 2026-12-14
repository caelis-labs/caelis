package runtime

import (
	"fmt"
	"reflect"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

// lockSubagentSlot protects an atomic registry change that also depends on
// a child revision or readiness. Wait for that child outside the registry,
// then recheck identity under both locks. Operation releases only need the
// child when there is a queued completion to inherit the operation slot.
func (tm *taskRuntime) lockSubagentSlot(taskID string, pendingOnly bool) func() {
	lookup := func() *subagentTask {
		task := tm.subagents[taskID]
		if pendingOnly {
			pending := tm.completions[taskID]
			if pending == nil {
				return nil
			}
			if task == nil {
				return pending.task
			}
		}
		return task
	}
	tm.mu.Lock()
	for {
		task := lookup()
		if task == nil {
			return tm.mu.Unlock
		}
		tm.mu.Unlock()
		task.mu.Lock()
		tm.mu.Lock()
		if lookup() == task {
			return func() {
				tm.mu.Unlock()
				task.mu.Unlock()
			}
		}
		task.mu.Unlock()
	}
}

// adoptCanonicalSubagentEntry publishes a loaded Task under the operation claim.
// Usage writers reuse this revision check without invoking history backfill.
func (tm *taskRuntime) adoptCanonicalSubagentEntry(entry *taskapi.Entry) *subagentTask {
	var fresh *subagentTask
	for {
		unlock := tm.lockSubagentSlot(entry.TaskID, false)
		if installed := tm.subagents[entry.TaskID]; installed != nil && installed.revision >= entry.Revision {
			unlock()
			return installed
		}
		if fresh != nil {
			tm.subagents[entry.TaskID] = fresh
			tm.rememberTaskHandleLocked(fresh.sessionRef.SessionID, fresh.handle)
			unlock()
			return fresh
		}
		unlock()
		fresh = tm.rehydrateSubagentTask(entry)
	}
}

// rebaseObservedSubagentTask keeps completion persistence revision-safe. It
// carries only Task lifecycle metadata; transient output belongs to Control's
// spool and never participates in this rebase.
func (tm *taskRuntime) rebaseObservedSubagentTask(task *subagentTask, current *taskapi.Entry) *taskapi.Entry {
	if tm == nil || task == nil || current == nil {
		return nil
	}
	task.activityApplyMu.Lock()
	task.mu.Lock()
	task.metadata = task.rebasedMetadataLocked(current)
	task.revision = current.Revision
	rebased := task.entrySnapshot(tm.runtime.now())
	task.mu.Unlock()
	task.activityApplyMu.Unlock()

	mergedSpec := session.CloneState(current.Spec)
	if mergedSpec == nil {
		mergedSpec = map[string]any{}
	}
	for key, value := range rebased.Spec {
		mergedSpec[key] = value
	}
	for _, key := range []string{subagentCancelPhaseKey, subagentCancelTurnSeqKey} {
		if _, kept := rebased.Spec[key]; !kept {
			delete(mergedSpec, key)
		}
	}
	rebased.Spec = mergedSpec
	return rebased
}

func (task *subagentTask) rebasedMetadataLocked(current *taskapi.Entry) map[string]any {
	liveMetadata := session.CloneState(task.metadata)
	mergedMetadata := session.CloneState(current.Metadata)
	if mergedMetadata == nil {
		mergedMetadata = map[string]any{}
	}
	for key, value := range liveMetadata {
		mergedMetadata[key] = value
	}
	for _, key := range []string{
		"final_event_persisted", subagentCancelPhaseKey, subagentCancelTurnSeqKey,
	} {
		if _, kept := liveMetadata[key]; !kept {
			delete(mergedMetadata, key)
		}
	}
	return mergedMetadata
}

func validateTaskActivityTarget(task *subagentTask, target agent.ChildEndpointRef) error {
	if task == nil {
		return fmt.Errorf("child activity Task is unavailable")
	}
	target = agent.NormalizeChildEndpointRef(target)
	task.mu.Lock()
	want := agent.ChildEndpointRef{
		ParticipantID: strings.TrimSpace(task.anchor.AgentID),
		SessionID:     strings.TrimSpace(task.anchor.SessionID),
		EndpointKey:   strings.TrimSpace(task.ref.TaskID),
		Role:          subagentParticipantRole(task),
		Placement:     placement.Normalize(task.target.Placement),
	}
	task.mu.Unlock()
	if target.ParticipantID != want.ParticipantID || target.SessionID != want.SessionID ||
		target.EndpointKey != want.EndpointKey || target.Role != want.Role ||
		!reflect.DeepEqual(target.Placement, want.Placement) {
		return fmt.Errorf("child activity endpoint no longer matches its Task")
	}
	return nil
}
