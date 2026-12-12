package file

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
)

func init() {
	sdkctx.RegisterLogicalFileStore(func(target any) bool {
		store, ok := target.(*Store)
		if !ok || store == nil {
			return false
		}
		store.durability = durabilityOps{
			syncFile:      func(*os.File) error { return nil },
			syncDirectory: func(string) error { return nil },
			configureSQLite: func(db *sql.DB) error {
				_, err := db.Exec(`PRAGMA synchronous = OFF`)
				return err
			},
		}
		return true
	})
}

// durabilityOps owns the persistence barriers used by the file store.
// Its zero value is the production implementation; tests may replace a
// specific operation to exercise failure boundaries or avoid measuring host
// storage latency when durability is outside the test's contract.
type durabilityOps struct {
	syncFile        func(*os.File) error
	syncDirectory   func(string) error
	configureSQLite func(*sql.DB) error
}

func (ops durabilityOps) SyncFile(file *os.File) error {
	if ops.syncFile != nil {
		return ops.syncFile(file)
	}
	return file.Sync()
}

func (ops durabilityOps) SyncDirectory(path string) error {
	if ops.syncDirectory != nil {
		return ops.syncDirectory(path)
	}
	return syncDir(path)
}

func (ops durabilityOps) ConfigureSQLite(db *sql.DB) error {
	if ops.configureSQLite == nil {
		return nil
	}
	return ops.configureSQLite(db)
}

// replaceDurableFile publishes a Session document or WAL. The rename is
// the commit point. Check short-lived authority after syncing the temporary
// file, then classify every failure after the rename as committed.
func (s *Store) replaceDurableFile(ctx context.Context, op fileOperation, path string, data []byte, beforeCommit func() error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if op == fileOperationReplaceDocument {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := s.durability.SyncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return err
		}
	}
	if err := replaceFile(ctx, s.diagnostics, op, tmpName, path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return committedDocumentWrite(err)
	}
	if err := s.durability.SyncDirectory(dir); err != nil {
		return committedDocumentWrite(err)
	}
	return nil
}
