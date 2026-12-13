//go:build windows

// Package winproc launches interactive (ConPTY) and non-terminal Windows
// processes atomically inside kill-on-close Job Objects.
package winproc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const procThreadAttributeJobList = 0x0002000d

// JobObject owns one kill-on-close Windows Job Object handle.
type JobObject struct {
	mu      sync.Mutex
	handle  windows.Handle
	drainMu sync.Mutex
	pending map[uint32]windows.Handle
}

type basicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// NewJob creates a Windows Job Object configured to kill all assigned processes
// when the last handle closes.
func NewJob() (*JobObject, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	return &JobObject{handle: handle}, nil
}

func (j *JobObject) Terminate(exitCode uint32) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return nil
	}
	return windows.TerminateJobObject(j.handle, exitCode)
}

func terminateRoot(root windows.Handle, code uint32) error {
	if root == 0 {
		return os.ErrProcessDone
	}
	err := windows.TerminateProcess(root, code)
	if err != nil {
		if event, waitErr := windows.WaitForSingleObject(root, 0); waitErr == nil && event == windows.WAIT_OBJECT_0 {
			return os.ErrProcessDone
		}
	}
	return err
}

func terminateRunningRoot(root windows.Handle, job *JobObject) (bool, error) {
	if root == 0 || job == nil {
		return false, nil
	}
	state, err := windows.WaitForSingleObject(root, 0)
	if err != nil {
		return false, err
	}
	if state == windows.WAIT_OBJECT_0 {
		return false, nil
	}
	if state != uint32(windows.WAIT_TIMEOUT) {
		return false, fmt.Errorf("unexpected root wait result %#x", state)
	}
	if err := job.Terminate(1); err != nil {
		return false, err
	}
	return true, nil
}

func (j *JobObject) waitEmpty(ctx context.Context) error {
	for {
		var info basicAccountingInformation
		if err := windows.QueryInformationJobObject(j.handle, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			return err
		}
		if info.ActiveProcesses == 0 {
			return nil
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// TerminateAndWait snapshots the Job members, terminates the tree, and waits
// for both Job accounting and every captured process handle to signal.
func (j *JobObject) TerminateAndWait(ctx context.Context, exitCode uint32) error {
	if j == nil {
		return nil
	}
	j.drainMu.Lock()
	defer j.drainMu.Unlock()
	if j.handle == 0 {
		return nil
	}
	snapshotErr := j.captureProcesses()
	terminateErr := j.Terminate(exitCode)
	return errors.Join(snapshotErr, terminateErr, j.waitTreeExit(ctx))
}

// WaitTreeExit requires both empty Job accounting and signaled process
// handles, including members captured before an earlier wait timed out.
func (j *JobObject) WaitTreeExit(ctx context.Context) error {
	if j == nil {
		return nil
	}
	j.drainMu.Lock()
	defer j.drainMu.Unlock()
	if j.handle == 0 {
		return nil
	}
	return errors.Join(j.captureProcesses(), j.waitTreeExit(ctx))
}

func (j *JobObject) waitTreeExit(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := j.waitEmpty(ctx); err != nil {
		return err
	}
	for pid, handle := range j.pending {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			event, err := windows.WaitForSingleObject(handle, 10)
			if err != nil {
				return err
			}
			if event == windows.WAIT_OBJECT_0 {
				_ = windows.CloseHandle(handle)
				delete(j.pending, pid)
				break
			}
		}
	}
	return nil
}

func (j *JobObject) captureProcesses() error {
	buffer := make([]byte, 4096)
	for {
		err := windows.QueryInformationJobObject(j.handle, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&buffer[0])), uint32(len(buffer)), nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			buffer = make([]byte, len(buffer)*2)
			continue
		}
		if err != nil {
			return err
		}
		count := *(*uint32)(unsafe.Pointer(&buffer[4]))
		ids := unsafe.Slice((*uintptr)(unsafe.Pointer(&buffer[8])), int(count))
		if j.pending == nil && len(ids) != 0 {
			j.pending = make(map[uint32]windows.Handle, len(ids))
		}
		for _, id := range ids {
			pid := uint32(id)
			if _, retained := j.pending[pid]; retained {
				continue
			}
			handle, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
			if openErr != nil {
				if errors.Is(openErr, windows.ERROR_INVALID_PARAMETER) {
					// The member vanished before we could capture its handle.
					continue
				}
				return openErr
			}
			j.pending[pid] = handle
		}
		return nil
	}
}

// Handle returns the native Job handle for PROC_THREAD_ATTRIBUTE_JOB_LIST.
func (j *JobObject) Handle() uintptr {
	if j == nil {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return uintptr(j.handle)
}

func (j *JobObject) Close() error {
	if j == nil {
		return nil
	}
	j.drainMu.Lock()
	defer j.drainMu.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return nil
	}
	for pid, handle := range j.pending {
		_ = windows.CloseHandle(handle)
		delete(j.pending, pid)
	}
	handle := j.handle
	j.handle = 0
	return windows.CloseHandle(handle)
}

func resolveApplicationPath(application string, owner string) (string, error) {
	application = strings.TrimSpace(application)
	if application == "" {
		return "", fmt.Errorf("%s: application is required", owner)
	}
	resolved, err := exec.LookPath(application)
	if err != nil {
		return "", fmt.Errorf("%s: resolve application %q: %w", owner, application, err)
	}
	if !filepath.IsAbs(resolved) {
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return "", fmt.Errorf("%s: make application path absolute: %w", owner, err)
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("%s: inspect application %q: %w", owner, resolved, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s: application %q is a directory", owner, resolved)
	}
	return resolved, nil
}

func environmentBlock(values []string) []uint16 {
	latest := make(map[string]string, len(values))
	for _, value := range values {
		index := strings.IndexByte(value, '=')
		if index < 0 {
			continue
		}
		if index == 0 {
			index = strings.IndexByte(value[1:], '=') + 1
			if index <= 0 {
				continue
			}
		}
		latest[strings.ToUpper(value[:index])] = value
	}
	normalized := make([]string, 0, len(latest))
	for _, value := range latest {
		normalized = append(normalized, value)
	}
	sort.Slice(normalized, func(i, j int) bool {
		return strings.ToUpper(normalized[i]) < strings.ToUpper(normalized[j])
	})
	block := utf16.Encode([]rune(strings.Join(normalized, "\x00")))
	return append(block, 0, 0)
}

func closeHandleOnError(retErr *error, handle windows.Handle) {
	if retErr != nil && *retErr != nil && handle != 0 {
		_ = windows.CloseHandle(handle)
	}
}

func handleValuePointer(handle windows.Handle) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&handle))
}
