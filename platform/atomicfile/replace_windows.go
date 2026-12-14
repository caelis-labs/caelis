//go:build windows

// Package atomicfile owns the platform-specific final replacement primitive
// shared by durable stores.
package atomicfile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const (
	windowsReplaceRetryLimit = 20
	windowsReplaceRetryDelay = 10 * time.Millisecond
)

// Replace retries transient Windows sharing and lock failures while preserving
// the source temporary file for every retry attempt.
func Replace(source, destination string) error {
	return replaceWith(source, destination, os.Rename, time.Sleep)
}

// ReplaceWriteThrough publishes a flushed temporary file with the Windows
// write-through flag. Use the same bounded conflict handling as Replace for
// readers outside the caller's mutation lock.
func ReplaceWriteThrough(source, destination string) error {
	return replaceWith(source, destination, moveWriteThrough, time.Sleep)
}

func moveWriteThrough(source, target string) error {
	sourcePath, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	targetPath, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(sourcePath, targetPath, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func replaceWith(source, destination string, rename func(string, string) error, sleep func(time.Duration)) error {
	var err error
	for attempt := 0; attempt < windowsReplaceRetryLimit; attempt++ {
		err = rename(source, destination)
		if err == nil || !retryableWindowsReplaceError(err) {
			return err
		}
		if attempt+1 < windowsReplaceRetryLimit {
			sleep(windowsReplaceRetryDelay)
		}
	}
	return err
}

func retryableWindowsReplaceError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
