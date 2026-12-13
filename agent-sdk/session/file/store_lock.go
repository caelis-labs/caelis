package file

import (
	"context"
	"os"
	"path/filepath"
	"strings"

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
// Current writers serialize on the operation lock below.
func (s *Store) withStoreLock(ctx context.Context, scope recoveryScope, fn func() error) error {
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

	barrier := transactionRecovery{scope: scope}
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

func (s *Store) withOperationLock(ctx context.Context, fn func(*storeRootLock) error) error {
	if err := s.mu.LockContext(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	value, _ := storeRootLocks.LoadOrStore(s.rootDir, &storeRootLock{})
	root := value.(*storeRootLock)
	if err := root.mu.LockContext(ctx); err != nil {
		return err
	}
	defer root.mu.Unlock()
	file, err := lockStoreFile(ctx, filepath.Join(s.rootDir, ".sessions.write.lock"), false)
	if err != nil {
		return err
	}
	defer func() { _ = unlockSessionStoreRoot(file) }()
	return fn(root)
}
