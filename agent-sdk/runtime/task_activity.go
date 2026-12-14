package runtime

import (
	"context"
	"maps"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// HasLiveTasks samples Task producers owned by this Runtime for the given
// Session. It does not resume Tasks, consume their output or finalize results.
// A status error keeps a live command active until exit can be confirmed.
// This sample cannot authorize releasing the Runtime.
func (r *Runtime) HasLiveTasks(ctx context.Context, ref session.SessionRef) bool {
	id := session.NormalizeSessionRef(ref).SessionID
	if r == nil || r.tasks == nil || id == "" {
		return false
	}
	tm := r.tasks
	// Never hold the registry lock across a Task lock or a sandbox call.
	tm.mu.RLock()
	commands := slices.Collect(maps.Values(tm.tasks))
	children := slices.Collect(maps.Values(tm.subagents))
	scripts := slices.Collect(maps.Values(tm.codeTasks))
	tm.mu.RUnlock()
	for _, script := range scripts {
		if script.sessionRef.SessionID == id {
			select {
			case <-script.done:
			default:
				return true
			}
		}
	}
	for _, child := range children {
		if child.sessionRef.SessionID == id && child.hasLiveProducer() {
			return true
		}
	}
	for _, command := range commands {
		command.mu.Lock()
		if command.sessionRef.SessionID != id || !command.running && command.startCleanupErr == nil {
			command.mu.Unlock()
			continue
		}
		process, starting := command.session, command.continuation.live()
		command.mu.Unlock()
		if process == nil {
			if starting {
				return true
			}
			continue
		}
		// After a yield the Task can retain its running flag until the model
		// collects the result. Status observes exit after output cleanup.
		if status, err := process.Status(ctx); err != nil || status.Running {
			return true
		}
	}
	return false
}
