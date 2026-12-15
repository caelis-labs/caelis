package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
)

func subagentTerminalID(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return ""
	}
	return "subagent-" + taskID
}

func (tm *taskRuntime) sessionTaskHandles(ctx context.Context, ref session.SessionRef, candidates ...string) ([]string, error) {
	if reader, ok := tm.store.(taskapi.AdmissionReader); ok {
		return reader.ListTaskHandles(ctx, ref, candidates...)
	}
	entries, err := tm.store.ListSession(ctx, ref)
	if err != nil {
		return nil, err
	}
	handles := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry != nil {
			handles = append(handles, firstNonEmpty(entry.Handle, taskStringValue(entry.Result["handle"]), taskStringValue(entry.Metadata["handle"]), taskSpecString(entry.Spec, "handle")))
		}
	}
	return handles, nil
}

type taskHandleSeries struct {
	sessionID, base string
}

func (tm *taskRuntime) reserveTaskHandle(ctx context.Context, activeSession session.Session, ref session.SessionRef, kind taskapi.Kind, hint string, requested string) (string, error) {
	ref = session.NormalizeSessionRef(ref)
	used := subagentHandlesFromSession(activeSession)
	local := tm.sessionTasks(ref.SessionID)
	for _, task := range local.commands {
		task.mu.Lock()
		used[taskapi.NormalizeHandle(task.handle)] = struct{}{}
		task.mu.Unlock()
	}
	for _, task := range local.children {
		task.mu.Lock()
		for _, handle := range []string{task.handle, taskStringValue(task.metadata["handle"]), taskStringValue(task.result["handle"])} {
			used[taskapi.NormalizeHandle(handle)] = struct{}{}
		}
		task.mu.Unlock()
	}
	delete(used, "")

	// The next suffix is only a hint. Recheck the durable index on each
	// reservation and the local claim at publication. A cold, dense series
	// can exhaust the window. Load its names once to find the first gap.
	series := taskHandleSeries{ref.SessionID, taskapi.NormalizeHandleBase(hint)}
	if series.base == "" {
		series.base = "task"
	}
	numbered := kind != taskapi.KindSubagent && requested == ""
	start := 1
	var candidates []string
	if requested != "" {
		candidates = []string{requested}
	}
	if numbered {
		tm.mu.RLock()
		start = max(start, tm.nextHandle[series])
		tm.mu.RUnlock()
		if _, ok := tm.store.(taskapi.AdmissionReader); ok && ref.SessionID != "" {
			for suffix := start; suffix < start+8; suffix++ {
				candidates = append(candidates, series.name(suffix))
			}
		}
	}
	for {
		if tm.store != nil && ref.SessionID != "" {
			handles, err := tm.sessionTaskHandles(ctx, ref, candidates...)
			if err != nil {
				return "", fmt.Errorf("list Task handles: %w", err)
			}
			for _, handle := range handles {
				used[taskapi.NormalizeHandle(handle)] = struct{}{}
			}
		}
		if !numbered {
			return tm.reserveSubagentHandle(ref.SessionID, used, hint, requested)
		}
		for suffix := start; len(candidates) == 0 || suffix < start+len(candidates); suffix++ {
			handle := series.name(suffix)
			if _, exists := used[handle]; exists {
				continue
			}
			if tm.claimTaskHandle(series, handle, suffix+1) {
				return handle, nil
			}
		}
		start += len(candidates)
		candidates = nil
	}
}

func (series taskHandleSeries) name(suffix int) string {
	if suffix == 1 {
		return series.base
	}
	return fmt.Sprintf("%s-%d", series.base, suffix)
}

func (tm *taskRuntime) reserveSubagentHandle(sessionID string, used map[string]struct{}, hint, requested string) (string, error) {
	for {
		handle := requested
		if handle == "" {
			handle = taskapi.AllocateHandle(used, hint)
		}
		if _, exists := used[handle]; exists {
			return "", fmt.Errorf("task handle %q is already in use", handle)
		}
		if tm.claimTaskHandle(taskHandleSeries{sessionID: sessionID}, handle, 0) {
			return handle, nil
		}
		used[handle] = struct{}{}
	}
}

func (tm *taskRuntime) claimTaskHandle(series taskHandleSeries, handle string, next int) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, exists := tm.handles[series.sessionID][handle]; exists {
		return false
	}
	tm.rememberTaskHandleLocked(series.sessionID, handle)
	if next > 0 && series.sessionID != "" {
		if tm.nextHandle == nil {
			tm.nextHandle = make(map[taskHandleSeries]int)
		}
		tm.nextHandle[series] = max(tm.nextHandle[series], next)
	}
	return true
}

func (tm *taskRuntime) rememberTaskHandleLocked(sessionID string, handle string) {
	sessionID = strings.TrimSpace(sessionID)
	handle = taskapi.NormalizeHandle(handle)
	if sessionID == "" || handle == "" {
		return
	}
	if tm.handles == nil {
		tm.handles = map[string]map[string]struct{}{}
	}
	if tm.handles[sessionID] == nil {
		tm.handles[sessionID] = map[string]struct{}{}
	}
	tm.handles[sessionID][handle] = struct{}{}
}

func (tm *taskRuntime) forgetTaskHandle(sessionID string, handle string) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.forgetTaskHandleLocked(sessionID, handle)
}

func (tm *taskRuntime) forgetTaskHandleLocked(sessionID string, handle string) {
	sessionID = strings.TrimSpace(sessionID)
	handle = taskapi.NormalizeHandle(handle)
	if sessionID == "" || handle == "" || tm.handles == nil {
		return
	}
	delete(tm.handles[sessionID], handle)
	if len(tm.handles[sessionID]) == 0 {
		delete(tm.handles, sessionID)
	}
}

func subagentHandlesFromSession(activeSession session.Session) map[string]struct{} {
	used := map[string]struct{}{}
	for _, participant := range activeSession.Participants {
		handle := taskapi.NormalizeHandle(participant.Label)
		if handle != "" {
			used[handle] = struct{}{}
		}
	}
	return used
}
