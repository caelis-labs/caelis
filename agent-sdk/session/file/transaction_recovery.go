package file

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type transactionRecovery struct {
	scope      recoveryScope
	indexedWAL string
	pointHeld  bool
	retained   map[string]string
	scanned    bool
	marker     transactionMarker
	deferred   bool
}

// Under the operation lock, use the exact indexed rollout for point access.
// Only an index miss (a creation WAL can predate its row), a namespace read,
// or final marker cleanup needs to enumerate rollout names.
func (s *Store) recoveryWork(ctx context.Context, root *storeRootLock, r *transactionRecovery) (func() error, error) {
	if !r.scope.all && r.scope.sessionID == "" {
		return nil, nil
	}
	marker, err := s.readTransactionRecoveryMarker()
	if err != nil || (!marker.present && root.recoveryInitialized.Load()) {
		return nil, err
	}
	if !r.scope.all && r.retained == nil {
		path, err := s.resolveDocumentPath(r.scope.sessionID, "")
		switch {
		case err == nil:
			wal := transactionPath(path)
			info, err := os.Lstat(wal)
			if os.IsNotExist(err) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			key := rolloutPathKey(s.rootDir, path)
			if key == "" || !info.Mode().IsRegular() {
				return nil, nil // readDocument still rejects a retained WAL.
			}
			r.indexedWAL = wal
			r.retained = make(map[string]string)
			return func() error { return s.recoverPendingTransaction(ctx, wal, key, r) }, nil
		case !errors.Is(err, session.ErrSessionNotFound):
			return nil, err
		}
	}

	// A writer that left another WAL invalidates the scan, including
	// one that began before the first marker was published.
	if !r.scanned || r.marker != marker {
		r.marker = marker
		return func() error { return s.scanTransactions(ctx, r) }, nil
	}
	// A partial scan must reserve unreadable creations before a retry can
	// choose another timestamp. Preserve all other reservations and the marker.
	if r.deferred && len(r.retained) == 0 {
		return nil, nil
	}
	// An indexed point recovery already committed its Session row. A clean
	// scan has no new reservations to publish. Never take the SQLite writer
	// under the exclusive gate to prune stale rows here. Lookups verify the
	// WAL still exists, and a full recovery owns that maintenance.
	if !r.pointHeld || len(r.retained) != 0 {
		if err := s.indexRetainedTransactions(r.retained, !r.deferred); err != nil || r.deferred {
			return nil, err
		}
	}
	if err := s.clearTransactionRecoveryMarker(ctx); err != nil {
		return nil, err
	}
	root.recoveryInitialized.Store(true)
	return nil, nil
}

func (s *Store) scanTransactions(ctx context.Context, r *transactionRecovery) error {
	if s.transactionRecoveryScan != nil {
		s.transactionRecoveryScan()
	}
	if r.retained == nil {
		r.retained = make(map[string]string)
	}
	r.deferred = false
	key := sanitizeSessionID(r.scope.sessionID)
	err := s.walkTransactions(ctx, func(path, physical string) error {
		if r.retained[path] == physical {
			return nil
		}
		var err error
		if !r.scope.all {
			match := path == r.indexedWAL
			if r.indexedWAL == "" && physical == key {
				match, err = s.matchesPendingCreation(path, key, r.scope.sessionID)
				if err != nil {
					return err
				}
			}
			if !match {
				r.deferred = true
				return nil
			}
		}
		return s.recoverPendingTransaction(ctx, path, physical, r)
	})
	r.scanned = err == nil
	return err
}

func (s *Store) walkTransactions(ctx context.Context, visit func(path, key string) error) error {
	return filepath.WalkDir(s.rootDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), transactionSuffix) {
			return nil
		}
		physical := rolloutPathKey(s.rootDir, strings.TrimSuffix(path, transactionSuffix))
		if physical == "" {
			return nil
		}
		return visit(path, physical)
	})
}

// Creation must reserve the physical address even before the first index row.
// A marker for a different Session alone does not require exclusive recovery.
func (s *Store) pendingCreation(ctx context.Context, id string) (bool, error) {
	// On a process's first miss there can be a legacy creation with
	// no marker. Check the names under the shared gate, even if a live
	// writer in another process prevents an exclusive root sweep.
	root := s.rootLock()
	initialized := root.recoveryInitialized.Load()
	if initialized {
		if _, err := os.Lstat(s.transactionRecoveryMarkerPath()); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
	} else if s.transactionRecoveryScan != nil {
		s.transactionRecoveryScan()
	}
	key := sanitizeSessionID(id)
	found, anyWAL := false, false
	err := s.walkTransactions(ctx, func(_ string, physical string) error {
		anyWAL = true
		if physical == key {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if !initialized && !anyWAL && err == nil {
		root.recoveryInitialized.Store(true)
	}
	return found, err
}

// A missing Session can have a committed creation without an index row.
// Exclude other indexed owners before touching their WAL or waiting on a
// lock. For an unindexed candidate only a validated identity can rule it out.
// Unreadable candidates still need the normal locked reservation path.
func (s *Store) matchesPendingCreation(path, key, id string) (bool, error) {
	doc := strings.TrimSuffix(path, transactionSuffix)
	rel, err := filepath.Rel(s.rootDir, doc)
	if err != nil {
		return false, err
	}
	db, err := s.openSessionIndex()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var owner string
	err = db.QueryRow(`SELECT session_id FROM sessions WHERE path IN (?, ?)`, rel, doc).Scan(&owner)
	if err == nil {
		return owner == id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	record, err := s.readRecoveryTransaction(path, key)
	if errors.Is(err, session.ErrUnreadableSession) || os.IsNotExist(err) {
		// A concurrent recovery may already have removed it. Recheck under lock.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return record.Document.Session.SessionID == id, nil
}

// A stalled writer in another Session must not prevent this indexed WAL
// from finishing. The caller holds the Session lock throughout. The marker
// can only be retired after a complete sweep and an exclusive recheck, so
// defer cleanup to the next listing if the namespace is busy or changed.
func (s *Store) recoverIndexedTransaction(ctx context.Context, path, id string) error {
	key := rolloutPathKey(s.rootDir, path)
	if key == "" {
		return session.ErrUnreadableSession
	}
	r := transactionRecovery{scope: recoveryScope{sessionID: id}, indexedWAL: transactionPath(path), pointHeld: true, retained: make(map[string]string)}
	if err := s.recoverPendingTransaction(ctx, r.indexedWAL, key, &r); err != nil {
		return err
	}
	if r.deferred || len(r.retained) > 0 {
		return retainedTransactionError(r.indexedWAL)
	}
	// This Session has already recovered. An unrelated unreadable directory
	// or a busy namespace can defer the sweep but must not break point reads.
	cleanup, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	// Observe the initial generation under the same exclusive barrier as
	// the final check. A writer could otherwise have published a marker
	// before the sweep but commit its WAL after the sweep passed that path.
	var sweep func() error
	if err := s.withOperationLock(cleanup, func(root *storeRootLock) error {
		var err error
		sweep, err = s.recoveryWork(cleanup, root, &r)
		return err
	}); err != nil || sweep == nil {
		return ctx.Err()
	}
	if err := sweep(); err != nil || r.deferred {
		return ctx.Err()
	}
	err := s.withOperationLock(cleanup, func(root *storeRootLock) error {
		// A changed generation schedules a fresh sweep. This operation
		// already recovered its own WAL; the listing owns any further work.
		_, err := s.recoveryWork(cleanup, root, &r)
		return err
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil
	}
	return err
}

// All callers lock the same root-relative WAL path, including namespace scans
// and creations that gain an index row during recovery. A sanitized filename
// alone can name many unrelated Sessions. Recheck after waiting outside the
// operation lock. Keep the lock file stable so process exit releases ownership.
func (s *Store) recoverPendingTransaction(ctx context.Context, path, key string, r *transactionRecovery) error {
	rel, err := filepath.Rel(s.rootDir, path)
	if err != nil {
		return err
	}
	name := fmt.Sprintf(".sessions.recovery-%x.lock", sha256.Sum256([]byte(rel)))
	lock, err := lockStoreFile(ctx, filepath.Join(s.rootDir, name), false)
	if err != nil {
		return err
	}
	defer func() { _ = unlockSessionStoreRoot(lock) }()
	var exists bool
	check := func() error {
		_, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		exists = err == nil
		return err
	}
	if r.pointHeld {
		gate, lockErr := s.lockNamespace(ctx, true)
		if lockErr != nil {
			return lockErr
		}
		defer func() { _ = unlockSessionStoreRoot(gate) }()
		err = check()
	} else {
		err = s.withOperationLock(ctx, func(*storeRootLock) error { return check() })
	}
	if err != nil || !exists {
		return err
	}
	err = s.recoverTransaction(ctx, path, key, r)
	if errors.Is(err, session.ErrUnreadableSession) {
		r.retained[path] = key
		return nil
	}
	if err != nil {
		return fmt.Errorf("agent-sdk/session/file: recover committed transaction %s: %w", path, err)
	}
	return nil
}

func (s *Store) readRecoveryTransaction(path, pathKey string) (persistedTransaction, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return persistedTransaction{}, err
	}
	record, err := decodePersistedTransaction(data)
	if err != nil {
		return persistedTransaction{}, fmt.Errorf("%w: %w", session.ErrUnreadableSession, err)
	}
	if sanitizeSessionID(record.Document.Session.SessionID) != pathKey {
		return persistedTransaction{}, fmt.Errorf("%w: transaction names a different Session than its rollout", session.ErrUnreadableSession)
	}
	documentPath := strings.TrimSuffix(path, transactionSuffix)
	if err := s.validateRecoveryIdentity(documentPath, record.Document.Session); err != nil {
		return persistedTransaction{}, err
	}
	return record, nil
}

func (s *Store) recoverTransaction(ctx context.Context, path, key string, r *transactionRecovery) error {
	record, err := s.readRecoveryTransaction(path, key)
	if err != nil {
		return err
	}
	if !r.scope.all && record.Document.Session.SessionID != r.scope.sessionID {
		r.deferred = true
		return nil
	}
	// Recovery uses the physical suffix. A prewarmed index belongs to the
	// caller's subsequent append and cannot authorize this committed batch.
	err = s.applyTransaction(ctx, path, record, nil)
	if errors.Is(err, session.ErrEventConflict) {
		return fmt.Errorf("%w: %w", session.ErrUnreadableSession, err)
	}
	return err
}

func (s *Store) validateRecoveryIdentity(documentPath string, sess session.Session) error {
	db, err := s.openSessionIndex()
	if err != nil {
		return err
	}
	defer db.Close()
	rel, err := filepath.Rel(s.rootDir, documentPath)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT session_id, app_name, user_id, created_at_ns, path FROM sessions WHERE session_id = ? OR path IN (?, ?)`, sess.SessionID, rel, documentPath)
	if err != nil {
		return err
	}
	defer rows.Close()
	indexed := false
	for rows.Next() {
		var id, app, user, path string
		var createdAt int64
		if err := rows.Scan(&id, &app, &user, &createdAt, &path); err != nil {
			return err
		}
		if id != sess.SessionID || app != sess.AppName || user != sess.UserID || createdAt != timeToUnixNano(sess.CreatedAt) || (path != rel && path != documentPath) {
			return fmt.Errorf("%w: transaction does not match indexed Session identity", session.ErrUnreadableSession)
		}
		indexed = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !indexed && (sess.CreatedAt.IsZero() || s.newDocumentPath(sess) != documentPath) {
		return fmt.Errorf("%w: transaction path does not match Session identity", session.ErrUnreadableSession)
	}
	return nil
}

// A creation WAL may be the only bytes on disk for its Session. Index the
// physical addresses of retained WALs before clearing the shared marker so an
// already-running process cannot recreate one under a different timestamp.
func (s *Store) indexRetainedTransactions(retained map[string]string, complete bool) error {
	db, err := s.openSessionIndex()
	if err != nil {
		return err
	}
	defer db.Close()
	if len(retained) == 0 {
		// DELETE takes the SQLite writer even for an empty table.
		// The namespace gate keeps reservations stable across this read.
		var stale bool
		if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM unreadable_transactions)").Scan(&stale); err != nil || !stale {
			return err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if complete {
		if _, err := tx.Exec(`DELETE FROM unreadable_transactions`); err != nil {
			return err
		}
	}
	for path, key := range retained {
		rel, err := filepath.Rel(s.rootDir, path)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO unreadable_transactions(path_key, path)
			SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sessions WHERE path IN (?, ?))
            ON CONFLICT(path_key, path) DO NOTHING`,
			key, rel, strings.TrimSuffix(rel, transactionSuffix), strings.TrimSuffix(path, transactionSuffix)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// unindexedTransactionError runs only after an exact Session lookup misses.
func (s *Store) unindexedTransactionError(db *sql.DB, id string) error {
	rows, err := db.Query(`SELECT path FROM unreadable_transactions WHERE path_key = ?`, sanitizeSessionID(id))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return err
		}
		path := filepath.Join(s.rootDir, rel)
		if !filepath.IsLocal(rel) || !strings.HasSuffix(rel, transactionSuffix) || rolloutPathKey(s.rootDir, strings.TrimSuffix(path, transactionSuffix)) != sanitizeSessionID(id) {
			return errors.New("agent-sdk/session/file: invalid transaction path in Session index")
		}
		if err := retainedTransactionError(path); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return session.ErrSessionNotFound
}

func retainedTransactionError(path string) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := decodePersistedTransaction(data); err != nil {
		return fmt.Errorf("%w: committed transaction %s: %w", session.ErrUnreadableSession, path, err)
	}
	return fmt.Errorf("%w: committed transaction %s conflicts with stored Session", session.ErrUnreadableSession, path)
}
