// Package filelock provides exclusive cross-process locks on stable files.
package filelock

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Acquire opens a private lock file, creating its parent directory if needed.
// Never remove or replace the file while it can still be used by another process.
func Acquire(ctx context.Context, path string) (io.Closer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("filelock: path is empty")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	return AcquireFile(ctx, file)
}

// AcquireFile takes ownership of an open file and closes it on failure or
// when the returned lock is closed. A successful non-blocking attempt wins
// concurrent cancellation. The context bounds waiting after contention.
func AcquireFile(ctx context.Context, file *os.File) (io.Closer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lock := &fileLock{file: file}
	if err := waitForLock(ctx, lock.try); err != nil {
		_ = file.Close()
		return nil, err
	}
	return lock, nil
}

func waitForLock(ctx context.Context, try func() (bool, error)) error {
	for {
		acquired, err := try()
		if acquired || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

type fileLock struct {
	file *os.File
	once sync.Once
	err  error
}

func (l *fileLock) Close() error {
	l.once.Do(func() {
		l.err = errors.Join(l.unlock(), l.file.Close())
	})
	return l.err
}
