package runtime

import (
	"context"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// Capture only membership and immutable Session identity under the registry
// lock. A command may be waiting for a backend or a child for durable state.
// Never let either lock become a prerequisite for work in another Session.
type sessionTaskSnapshot struct {
	commands map[string]*commandTask
	children map[string]*subagentTask
	scripts  map[string]*codeModeTask
}

func (tm *taskRuntime) sessionTasks(id string) sessionTaskSnapshot {
	out := sessionTaskSnapshot{
		commands: make(map[string]*commandTask),
		children: make(map[string]*subagentTask),
		scripts:  make(map[string]*codeModeTask),
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	for key, command := range tm.tasks {
		if command != nil && strings.TrimSpace(command.sessionRef.SessionID) == id {
			out.commands[key] = command
		}
	}
	for key, child := range tm.subagents {
		if child != nil && strings.TrimSpace(child.sessionRef.SessionID) == id {
			out.children[key] = child
		}
	}
	for key, script := range tm.codeTasks {
		if script != nil && script.sessionRef.SessionID == id {
			out.scripts[key] = script
		}
	}
	return out
}

// HasLiveTasks samples Task producers owned by this Runtime for the given
// Session. It does not resume Tasks, consume their output or finalize results.
// A status error keeps a live command active until exit can be confirmed.
// This sample cannot authorize releasing the Runtime.
func (r *Runtime) HasLiveTasks(ctx context.Context, ref session.SessionRef) bool {
	id := session.NormalizeSessionRef(ref).SessionID
	if r == nil || r.tasks == nil || id == "" {
		return false
	}
	active := r.tasks.sessionTasks(id)
	for _, script := range active.scripts {
		select {
		case <-script.done:
		default:
			return true
		}
	}
	for _, child := range active.children {
		if child.hasLiveProducer() {
			return true
		}
	}
	for _, command := range active.commands {
		command.mu.Lock()
		if !command.running && command.startCleanupErr == nil {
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
