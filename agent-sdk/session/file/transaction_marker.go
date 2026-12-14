package file

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Overlapping writes under the shared namespace gate can use one already
// durable marker. Only successful completion of the last writer can retire
// it. Never wait for a writer to finish publishing a new marker or WAL.
type markerClaims struct {
	mu     sync.Mutex
	active *markerClaim
}
type markerClaim struct {
	generation string
	users      int
	failed     bool
}

func (s *Store) claimTransactionMarker(ctx context.Context) (*markerClaim, error) {
	group := &s.rootLock().claims
	group.mu.Lock()
	if active := group.active; active != nil {
		active.users++
		group.mu.Unlock()
		return active, nil
	}
	group.mu.Unlock()
	claim := &markerClaim{generation: rand.Text() + "\n", users: 1}
	if err := s.updateTransactionMarker(ctx, claim.generation, true); err != nil {
		return nil, err
	}
	group.mu.Lock()
	group.active = claim
	group.mu.Unlock()
	return claim, nil
}

func (s *Store) releaseTransactionMarker(ctx context.Context, claim *markerClaim, finished bool) error {
	group := &s.rootLock().claims
	group.mu.Lock()
	claim.failed = claim.failed || !finished
	claim.users--
	if claim.users != 0 {
		group.mu.Unlock()
		return nil
	}
	if group.active == claim {
		group.active = nil
	}
	group.mu.Unlock()
	if claim.failed {
		return nil
	}
	return s.updateTransactionMarker(ctx, claim.generation, false)
}

// Each claim adds a unique line before committing its WAL and removes
// only that line on success. Completions can arrive in any order. A legacy,
// interrupted or overlong marker always leaves a signal for a full sweep.
// A namespace sweep compares the whole generation under its exclusive gate.
func (s *Store) updateTransactionMarker(ctx context.Context, generation string, begin bool) error {
	var file *os.File
	removed := false
	err := s.withMarkerLock(ctx, func() error {
		current, err := s.readTransactionRecoveryMarker()
		if err != nil {
			return err
		}
		next := current.generation
		if begin {
			if current.present && (len(next) == 0 || len(next) > 4096) {
				next = "pending-" + rand.Text() + "\n"
			}
			next = generation + next
		} else {
			before, after, found := strings.Cut("\n"+next, "\n"+generation)
			if !found {
				return nil
			}
			next = strings.TrimPrefix(before+"\n"+after, "\n")
			if next == "" {
				removed = true
				return removeFile(ctx, s.diagnostics, fileOperationRemoveRecoveryMarker, s.transactionRecoveryMarkerPath())
			}
		}
		file, err = os.OpenFile(s.transactionRecoveryMarkerPath(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(file, "%x\n%s", sha256.Sum256([]byte(next)), next)
		// On cleanup the marker already exists durably. A stale token is
		// safe after a crash. Close before another writer removes the file.
		if !begin {
			closeErr := file.Close()
			file = nil
			if err == nil {
				err = closeErr
			}
		}
		return err
	})
	// Sync only after leaving the short inter-process marker critical
	// section. A concurrent writer cannot remove this outstanding line.
	if file != nil {
		if err == nil {
			err = s.durability.SyncFile(file)
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
	}
	if err == nil && (begin || removed) {
		err = s.durability.SyncDirectory(s.rootDir)
	}
	return err
}

func (s *Store) withMarkerLock(ctx context.Context, fn func() error) error {
	mu := &s.rootLock().marker
	if err := mu.LockContext(ctx); err != nil {
		return err
	}
	defer mu.Unlock()
	lock, err := lockStoreFile(ctx, filepath.Join(s.rootDir, ".sessions.marker.lock"), false)
	if err != nil {
		return err
	}
	defer func() { _ = unlockSessionStoreRoot(lock) }()
	return fn()
}

func (s *Store) transactionRecoveryMarkerPath() string {
	return filepath.Join(s.normalizedRootDir(), transactionRecoveryMarkerFilename)
}

type transactionMarker struct {
	present    bool
	generation string
}

func (s *Store) readTransactionRecoveryMarker() (transactionMarker, error) {
	data, err := os.ReadFile(s.transactionRecoveryMarkerPath())
	if os.IsNotExist(err) {
		return transactionMarker{}, nil
	}
	if err != nil {
		return transactionMarker{}, err
	}
	// Truncation can leave a prefix containing a complete writer token.
	// Never let that writer clear a torn (or pre-token) marker. Keep it
	// opaque until a full namespace sweep has accounted for every WAL.
	sum, tokens, ok := strings.Cut(string(data), "\n")
	if !ok || sum != fmt.Sprintf("%x", sha256.Sum256([]byte(tokens))) {
		tokens = fmt.Sprintf("pending-%x\n", sha256.Sum256(data))
	}
	return transactionMarker{present: true, generation: tokens}, nil
}

func (s *Store) clearTransactionRecoveryMarker(ctx context.Context) error {
	path := s.transactionRecoveryMarkerPath()
	if err := removeFile(ctx, s.diagnostics, fileOperationRemoveRecoveryMarker, path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return s.durability.SyncDirectory(filepath.Dir(path))
}
