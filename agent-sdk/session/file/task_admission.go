package file

import (
	"context"
	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
)

var _ task.AdmissionReader = (*TaskStore)(nil)

// ListRecoveryTasks leaves terminal command and script payloads on disk.
// Every subagent still needs its lifecycle reconciled even after completion.
func (s *TaskStore) ListRecoveryTasks(ctx context.Context, ref session.SessionRef) ([]*task.Entry, error) {
	return s.listSession(ctx, ref, " AND ("+taskRecoveryPredicate+")")
}

// ListTaskHandles uses the same Session scope and handle normalization as
// ListSession. The final Task write still checks handle ownership atomically.
func (s *TaskStore) ListTaskHandles(ctx context.Context, ref session.SessionRef) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.store == nil {
		return nil, fmt.Errorf("agent-sdk/session/file: task store is not initialized")
	}
	ref = session.NormalizeSessionRef(ref)
	if ref.SessionID == "" {
		return nil, nil
	}
	var handles []string
	err := s.store.withIndexLock(ctx, func() error {
		db, err := s.store.openTaskIndex()
		if err != nil {
			return err
		}
		defer db.Close()
		rows, err := db.QueryContext(ctx, "SELECT handle FROM tasks"+taskIndexSessionScope, ref.SessionID, ref.AppName, ref.UserID, ref.WorkspaceKey)
		if err != nil {
			return err
		}
		defer rows.Close()
		legacy := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			if strings.TrimSpace(name) == "" {
				legacy = true
				continue
			}
			handles = append(handles, task.NormalizeHandle(name))
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if legacy {
			// Rows written before handle denormalization may carry the
			// identity only inside Result, Metadata or Spec.
			entries, err := s.store.listTaskIndex(ctx, ref, " AND trim(handle) = ''")
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Handle != "" {
					handles = append(handles, entry.Handle)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return handles, nil
}
