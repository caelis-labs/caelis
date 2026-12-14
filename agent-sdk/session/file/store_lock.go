package file

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// A point operation needs only its own committed WAL. Namespace snapshots
// and administrative rewrites need every Session, while Task-only queries
// do not read Session documents or the Session listing.
type recoveryScope struct {
	sessionID string
	all       bool
}

func (s *Store) withSessionLock(ctx context.Context, ref session.SessionRef, fn func() error) error {
	return s.withStoreLock(ctx, recoveryScope{sessionID: strings.TrimSpace(ref.SessionID)}, fn)
}

func (s *Store) withRootLockContext(ctx context.Context, fn func() error) error {
	return s.withStoreLock(ctx, recoveryScope{all: true}, fn)
}

func (s *Store) withIndexLock(ctx context.Context, fn func() error) error {
	return s.withStoreLock(ctx, recoveryScope{}, fn)
}

// Keep the original root lock shared throughout recovery and the operation.
// This excludes older exclusive-lock writers while allowing unrelated Sessions
// to proceed. Keep this gate while file Stores can be opened by those writers.
// Indexed operations share the namespace gate, which remains exclusive for
// legacy writers, recovery decisions and namespace-wide changes.
func (s *Store) withStoreLock(ctx context.Context, scope recoveryScope, fn func() error) (result error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.rootDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(s.rootDir, 0o700); err != nil {
		return err
	}
	gate, err := lockStoreFile(ctx, filepath.Join(s.rootDir, lockFilename), true)
	if err != nil {
		return err
	}
	defer func() { _ = unlockSessionStoreRoot(gate) }()

	started := time.Now()
	if !scope.all {
		handled, err := s.tryPointOperation(ctx, scope.sessionID, fn)
		if handled || err != nil {
			return err
		}
	}
	barrier := transactionRecovery{scope: scope}
	defer func() { s.reportOperation("namespace", started, result) }()
	for {
		var work func() error
		err := s.withOperationLock(ctx, func(root *storeRootLock) error {
			var err error
			work, err = s.recoveryWork(ctx, root, &barrier)
			if err != nil || work != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return fn()
		})
		if err != nil || work == nil {
			return err
		}
		// Never wait for a recovery, walk the root or apply a WAL under
		// the operation or cache locks. Only recovery may be repeated.
		if err := work(); err != nil {
			return err
		}
	}
}

func (s *Store) rootLock() *storeRootLock {
	value, _ := storeRootLocks.LoadOrStore(s.rootDir, &storeRootLock{})
	return value.(*storeRootLock)
}

func (s *Store) withOperationLock(ctx context.Context, fn func(*storeRootLock) error) error {
	root := s.rootLock()
	if err := root.mu.LockContext(ctx); err != nil {
		return err
	}
	defer root.mu.Unlock()
	file, err := s.lockNamespace(ctx, false)
	if err != nil {
		return err
	}
	defer func() { _ = unlockSessionStoreRoot(file) }()
	return fn(root)
}

// File locks poll without queuing. Briefly hold back new shared entries
// while a namespace snapshot drains existing writers. A stalled writer
// cannot keep unrelated Sessions behind it. This applies only to admission,
// never to the actual namespace lock used throughout each operation.
func (s *Store) lockNamespace(ctx context.Context, shared bool) (*os.File, error) {
	path := filepath.Join(s.rootDir, ".sessions.write.lock")
	admission, err := s.drainPointWriters(ctx, filepath.Join(s.rootDir, ".sessions.admission.lock"), shared)
	if err == nil {
		if !shared {
			var file *os.File
			file, err = s.drainPointWriters(ctx, path, false)
			_ = unlockSessionStoreRoot(admission)
			if err == nil {
				return file, nil
			}
		} else {
			_ = unlockSessionStoreRoot(admission)
		}
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if shared && err != nil {
		// A local listing should surrender priority at the next poll
		// instead of delaying every subsequent point operation.
		s.rootLock().bypasses.Add(1)
	}
	return lockStoreFile(ctx, path, shared)
}

// Several concurrent flushes can occupy a whole polling window before
// the first one finishes. Let an exclusive request keep its place while
// draining that burst. Point callers still bypass priority after one
// window with no completions, even if several writers are stuck. The
// actual namespace lock is mandatory on both paths.
func (s *Store) drainPointWriters(ctx context.Context, path string, shared bool) (*os.File, error) {
	root := s.rootLock()
	bypasses := root.bypasses.Load()
	for attempt := 0; attempt < 6; attempt++ {
		progress := root.completed.Load()
		budget := 175 * time.Millisecond
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)/3)
		}
		priority, cancel := context.WithTimeout(ctx, budget)
		gate, err := lockStoreFile(priority, path, shared)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return gate, err
		}
		quiet := root.completed.Load() == progress
		if root.bypasses.Load() != bypasses || quiet && (shared || root.runningPoints.Load() < 2) {
			return nil, err
		}
	}
	return nil, context.DeadlineExceeded
}

// An indexed Session has a stable physical address. Hold a Session lock
// across the WAL check and operation. Never upgrade a shared gate in place.
// Only fall back before invoking fn, even on ambiguous commit errors.
func (s *Store) tryPointOperation(ctx context.Context, id string, fn func() error) (bool, error) {
	start := time.Now()
	if id != "" {
		unlock, err := s.rootLock().points.lock(ctx, id)
		if err != nil {
			s.reportOperation("point_wait", start, err)
			return false, err
		}
		defer unlock()
		name := fmt.Sprintf(".sessions.point-%x.lock", sha256.Sum256([]byte(id)))
		point, err := lockStoreFile(ctx, filepath.Join(s.rootDir, name), false)
		if err != nil {
			s.reportOperation("point_wait", start, err)
			return false, err
		}
		defer func() { _ = unlockSessionStoreRoot(point) }()
	}
	gate, err := s.lockNamespace(ctx, true)
	if err != nil {
		s.reportOperation("namespace_wait", start, err)
		return false, err
	}
	root := s.rootLock()
	defer func() {
		if gate != nil {
			root.completed.Add(1)
			_ = unlockSessionStoreRoot(gate)
		}
	}()
	if id != "" {
		path, err := s.resolveDocumentPath(id, "")
		switch {
		case errors.Is(err, session.ErrSessionNotFound):
			// Serialize only allocations that can name the same rollout,
			// including case variants on case-insensitive file systems.
			key := strings.ToLower(sanitizeSessionID(id))
			name := fmt.Sprintf(".sessions.create-%x.lock", sha256.Sum256([]byte(key)))
			create, err := lockStoreFile(ctx, filepath.Join(s.rootDir, name), false)
			if err != nil {
				return false, err
			}
			defer func() { _ = unlockSessionStoreRoot(create) }()
			if pending, err := s.pendingCreation(ctx, id); err != nil || pending {
				return false, err
			}
		case err != nil:
			return false, err
		default:
			if info, statErr := os.Lstat(transactionPath(path)); statErr == nil {
				if !info.Mode().IsRegular() {
					return false, session.ErrUnreadableSession
				}
				// Namespace scans lock the WAL before checking the namespace.
				// Keep our Session reservation but respect that same order.
				if err = unlockSessionStoreRoot(gate); err != nil {
					gate = nil
					return false, err
				}
				gate = nil
				if err = s.recoverIndexedTransaction(ctx, path, id); err != nil {
					return false, err
				}
				gate, err = s.lockNamespace(ctx, true)
				if err != nil {
					return false, err
				}
			} else if !os.IsNotExist(statErr) {
				return false, statErr
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.reportOperation("point_wait", start, nil)
	// Count only work holding the shared gate, never a waiter outside it.
	root.runningPoints.Add(1)
	defer root.runningPoints.Add(-1)
	start = time.Now()
	err = fn()
	s.reportOperation("point_work", start, err)
	return true, err
}

func (s *Store) reportOperation(phase string, start time.Time, err error) {
	if s.diagnostics == nil {
		return
	}
	elapsed := time.Since(start)
	outcome := "slow"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "deadline"
	case elapsed < time.Second:
		return
	case errors.Is(err, context.Canceled):
		outcome = "cancelled"
	case err != nil:
		outcome = "error"
	}
	s.diagnostics.Warn("Session store phase", "phase", phase, "elapsed_ms", elapsed.Milliseconds(), "outcome", outcome, "committed", session.IsCommitted(err) || documentWriteCommitted(err))
}

// Classify only typed facts. Never emit IDs, tool names, paths or raw errors.
func appendPhase(events []*session.Event) string {
	if len(events) != 1 || events[0] == nil {
		return "append_batch"
	}
	e := events[0]
	switch {
	case session.IsModelInvocationReceipt(e):
		return "append_model_receipt"
	case e.Type == session.EventTypeUser:
		return "append_input"
	case e.Type == session.EventTypeToolCall:
		return "append_tool_intent"
	case e.Type == session.EventTypeToolResult:
		return "append_tool_result"
	case e.Approval != nil:
		return "append_approval"
	default:
		return "append_event"
	}
}
