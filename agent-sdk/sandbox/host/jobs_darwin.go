package host

import (
	"errors"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Use the numeric PID list for the effective user. The release builds
// without cgo. SYS_PROC_INFO is the Darwin proc_listpids entry point.
func jobPIDs() ([]int32, error) {
	const (
		procInfoCallListPIDs = 1
		procUIDOnly          = 4
	)
	for size := 1024; size <= 1<<20; size *= 2 {
		ids := make([]int32, size)
		bytes := uintptr(size) * unsafe.Sizeof(ids[0])
		n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO,
			procInfoCallListPIDs, procUIDOnly, uintptr(os.Geteuid()), 0,
			uintptr(unsafe.Pointer(&ids[0])), bytes)
		if errno != 0 {
			return nil, errno
		}
		if n%unsafe.Sizeof(ids[0]) != 0 {
			return nil, errors.New("invalid Darwin PID list size")
		}
		if n >= bytes {
			continue
		}
		return ids[:n/unsafe.Sizeof(ids[0])], nil
	}
	return nil, errors.New("process ID list exceeds the Darwin buffer limit")
}

func watchJob(pid int) (int, error) {
	q, err := unix.Kqueue()
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(q)
	// The queue is readable only for this process's exit.
	event := unix.Kevent_t{
		Ident: uint64(pid), Filter: unix.EVFILT_PROC,
		Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT,
	}
	if _, err = unix.Kevent(q, []unix.Kevent_t{event}, nil, nil); err != nil {
		_ = unix.Close(q)
		return -1, err
	}
	return q, nil
}

func killJob(_ int, pid int) error { return unix.Kill(pid, unix.SIGKILL) }
