package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireRejectsCanceledContextBeforePreparingLockFile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "nested", "authority.lock")

	lock, err := Acquire(ctx, path)
	if lock != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire() = %T, %v, want nil, context.Canceled", lock, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock path after canceled Acquire() = %v, want not created", err)
	}
}

func TestWaitForLockLetsSuccessfulAttemptWinConcurrentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err := waitForLock(ctx, func() (bool, error) {
		attempts++
		cancel()
		return true, nil
	})
	if err != nil || attempts != 1 {
		t.Fatalf("waitForLock() = %v after %d attempts, want one successful attempt", err, attempts)
	}
}

func TestWaitForLockStopsCanceledWaitAfterContention(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err := waitForLock(ctx, func() (bool, error) {
		attempts++
		cancel()
		return false, nil
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("waitForLock() = %v after %d attempts, want context.Canceled after one busy attempt", err, attempts)
	}
}

func TestContendedFileClosesOnTimeoutAndCanBeReacquired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json.lock")
	first, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := AcquireFile(ctx, file); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock error = %v, want deadline exceeded", err)
	}
	// Stat on Windows can report GetFileType's invalid handle after Close.
	// A second Close checks ownership without querying the native handle.
	if err := file.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Close after timed-out AcquireFile = %v, want os.ErrClosed", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}
