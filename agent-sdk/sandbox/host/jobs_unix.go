//go:build darwin || linux

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// The leader has been reaped. Shell job control can leave groups outside
// its original process group, even with no inherited pipes. Only the private
// kernel session identifies our jobs after reparenting.
func drainCancelledJobs(sid int) error {
	if sid <= 1 {
		return fmt.Errorf("invalid command session %d", sid)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := jobPIDs()
		if err != nil {
			return fmt.Errorf("inspect jobs for session %d: %w", sid, err)
		}
		if !slices.Contains(pids, int32(os.Getpid())) {
			return errors.New("incomplete process ID list")
		}
		changed := false
		for _, id := range pids {
			pid := int(id)
			if pid <= 1 || pid == os.Getpid() {
				continue
			}
			member, err := commandJob(pid, sid)
			if err != nil {
				return err
			}
			if !member {
				continue
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("drain jobs for session %d: %w", sid, context.DeadlineExceeded)
			}
			exited, err := stopJob(pid, sid, deadline)
			if err != nil {
				return fmt.Errorf("session %d job %d: %w", sid, pid, err)
			}
			changed = changed || exited
		}
		if !changed {
			return nil
		}
		// A job could fork before the signal. Check for new members after
		// the exit notification instead of polling a PID for disappearance.
	}
}

// Check again after opening the exit watcher, immediately before signalling.
func commandJob(pid, sid int) (bool, error) {
	member, err := unix.Getsid(pid)
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check command session membership: %w", err)
	}
	if member != sid {
		return false, nil
	}
	// A new leader with the old PID invalidates the ownership proof.
	if _, err := unix.Getsid(sid); err == nil {
		return false, fmt.Errorf("command session ID %d was reused", sid)
	} else if !errors.Is(err, unix.ESRCH) {
		return false, fmt.Errorf("check reaped command leader %d: %w", sid, err)
	}
	return true, nil
}

// stopJob reports whether the set of live members changed. An already
// terminated process (including a Linux zombie) needs no further action.
func stopJob(pid, sid int, deadline time.Time) (bool, error) {
	fd, err := watchJob(pid)
	if errors.Is(err, unix.ESRCH) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	watch := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	exited, err := jobExited(watch, 0)
	if err != nil || exited {
		return false, err
	}
	if member, err := commandJob(pid, sid); err != nil || !member {
		return !member, err
	}
	if err := killJob(fd, pid); err != nil && !errors.Is(err, unix.ESRCH) {
		return false, err
	}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, context.DeadlineExceeded
		}
		exited, err := jobExited(watch, int(remaining.Milliseconds())+1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil && !exited {
			return false, context.DeadlineExceeded
		}
		return exited, err
	}
}

func jobExited(watch []unix.PollFd, timeout int) (bool, error) {
	n, err := unix.Poll(watch, timeout)
	if err != nil || n == 0 {
		return false, err
	}
	if watch[0].Revents&unix.POLLIN == 0 {
		return false, fmt.Errorf("unexpected job exit events %#x", watch[0].Revents)
	}
	return true, nil
}
