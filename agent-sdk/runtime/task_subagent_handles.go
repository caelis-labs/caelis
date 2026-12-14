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

func (tm *taskRuntime) sessionTaskHandles(ctx context.Context, ref session.SessionRef) ([]string, error) {
	if reader, ok := tm.store.(taskapi.AdmissionReader); ok {
		return reader.ListTaskHandles(ctx, ref)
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

func (tm *taskRuntime) reserveTaskHandle(ctx context.Context, activeSession session.Session, ref session.SessionRef, kind taskapi.Kind, hint string, requested string) (string, error) {
	used := subagentHandlesFromSession(activeSession)
	sessionID := strings.TrimSpace(ref.SessionID)
	if tm.store != nil && sessionID != "" {
		handles, err := tm.sessionTaskHandles(ctx, session.NormalizeSessionRef(ref))
		if err != nil {
			return "", fmt.Errorf("list Task handles: %w", err)
		}
		for _, handle := range handles {
			if normalized := taskapi.NormalizeHandle(handle); normalized != "" {
				used[normalized] = struct{}{}
			}
		}
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for _, task := range tm.tasks {
		if task == nil || strings.TrimSpace(task.sessionRef.SessionID) != sessionID {
			continue
		}
		task.mu.Lock()
		handle := taskapi.NormalizeHandle(task.handle)
		task.mu.Unlock()
		if handle != "" {
			used[handle] = struct{}{}
		}
	}
	for _, task := range tm.subagents {
		if task == nil || strings.TrimSpace(task.sessionRef.SessionID) != sessionID {
			continue
		}
		task.mu.Lock()
		handles := []string{task.handle, taskStringValue(task.metadata["handle"]), taskStringValue(task.result["handle"])}
		task.mu.Unlock()
		for _, handle := range handles {
			if normalized := taskapi.NormalizeHandle(handle); normalized != "" {
				used[normalized] = struct{}{}
			}
		}
	}
	if sessionID != "" {
		for handle := range tm.handles[sessionID] {
			if normalized := taskapi.NormalizeHandle(handle); normalized != "" {
				used[normalized] = struct{}{}
			}
		}
	}
	if requested != "" {
		if _, exists := used[requested]; exists {
			return "", fmt.Errorf("task handle %q is already in use", requested)
		}
		tm.rememberTaskHandleLocked(sessionID, requested)
		return requested, nil
	}
	handle := allocateTaskHandle(used, kind, hint)
	tm.rememberTaskHandleLocked(sessionID, handle)
	return handle, nil
}

func allocateTaskHandle(used map[string]struct{}, kind taskapi.Kind, hint string) string {
	if kind == taskapi.KindSubagent {
		return taskapi.AllocateHandle(used, hint)
	}
	base := taskapi.NormalizeHandleBase(hint)
	if base == "" {
		base = "task"
	}
	for suffix := 1; ; suffix++ {
		candidate := base
		if suffix > 1 {
			candidate = fmt.Sprintf("%s-%d", base, suffix)
		}
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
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
