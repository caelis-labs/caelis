package runtime

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestHasLiveTasksTracksEachProducerInItsSession(t *testing.T) {
	r := &Runtime{}
	r.tasks = newTaskRuntime(r, nil)
	ref := session.SessionRef{SessionID: "worker"}
	exited := false
	r.tasks.tasks["uncollected"] = &commandTask{sessionRef: ref, running: true, session: &yieldProbeSandboxSession{statusRunning: &exited}}
	r.tasks.tasks["other"] = &commandTask{sessionRef: session.SessionRef{SessionID: "other"}, running: true, session: &yieldProbeSandboxSession{}}
	check := func(phase string, want bool) {
		t.Helper()
		if got := r.HasLiveTasks(t.Context(), ref); got != want {
			t.Fatalf("%s: HasLiveTasks = %t, want %t", phase, got, want)
		}
	}
	check("only other Session running", false)
	startup := &taskContinuation{done: make(chan struct{})}
	r.tasks.tasks["starting"] = &commandTask{sessionRef: ref, running: true, continuation: startup}
	check("waiting to start", true)
	close(startup.done)
	check("lost producer", false)

	child := &subagentTask{sessionRef: ref, running: true, producerLive: true}
	r.tasks.subagents["child"] = child
	check("subagent", true)
	child.running, child.producerLive = false, false
	check("resident child", false)
	child.pendingInput = &childTaskActivity{}
	check("child follow-up", true)
	child.pendingInput.settled.Store(true)
	check("completed follow-up", false)

	script := &codeModeTask{sessionRef: ref, done: make(chan struct{})}
	r.tasks.codeTasks = map[string]*codeModeTask{"script": script}
	check("script", true)
	close(script.done)
	check("completed script", false)
}
