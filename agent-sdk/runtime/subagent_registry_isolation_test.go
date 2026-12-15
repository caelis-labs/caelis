package runtime

import (
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

func TestSubagentRegistryIsolationDuringLifecycle(t *testing.T) {
	for _, action := range []string{"invalidate", "adopt", "enqueue", "handoff", "rebase"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			store, active, _ := codeModeStore(t)
			ref := active.SessionRef
			const id = "busy"
			entry := &taskapi.Entry{TaskID: id, Session: ref, Kind: taskapi.KindSubagent, State: taskapi.StateCompleted, Revision: 1}
			task := &subagentTask{sessionRef: ref, revision: 1, turnSeq: 1}
			tm := newTaskRuntime(&Runtime{}, sessionfile.NewTaskStore(store))
			tm.subagents[id] = task
			completion := &subagentCompletion{ctx: ctx, result: taskapi.DelegationResult{TaskID: id}, task: task, turnSeq: 1, done: make(chan struct{})}
			mu := &task.mu
			var run func()
			switch action {
			case "invalidate":
				run = func() { tm.invalidateSubagentTask(ref, id, 1) }
			case "adopt":
				run = func() { tm.adoptCanonicalSubagentEntry(entry) }
			case "enqueue":
				run = func() { tm.enqueueSubagentCompletion(completion) }
			case "handoff":
				run, _ = tm.tryClaimSubagentOperation(ref, id)
				tm.completions[id] = completion
			case "rebase":
				entry.Revision = 0
				if err := tm.store.Upsert(ctx, entry); err != nil {
					t.Fatal(err)
				}
				completion.observedTerminal = true
				tm.completions[id] = completion
				mu = &task.activityApplyMu
				run = func() { tm.refreshSubagentCompletionTask(completion) }
			}
			mu.Lock()
			started := make(chan struct{})
			done := make(chan struct{})
			go func() { close(started); run(); close(done) }()
			<-started
			select {
			case <-done:
				mu.Unlock()
				t.Fatal("lifecycle operation skipped required reconciliation")
			case <-time.After(25 * time.Millisecond):
			}
			peer := make(chan bool, 1)
			go func() {
				release, ok := tm.tryClaimSubagentOperation(session.SessionRef{SessionID: "healthy"}, "other")
				if ok {
					release()
				}
				peer <- ok
			}()
			select {
			case ok := <-peer:
				if !ok {
					t.Error("peer rejected")
				}
			case <-time.After(time.Second):
				t.Error("peer blocked by unrelated Task lifecycle")
			}
			mu.Unlock()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("lifecycle operation did not finish")
			}
		})
	}
}
