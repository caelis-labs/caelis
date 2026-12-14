package host

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func jobPIDs() ([]int32, error) {
	proc, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer proc.Close()
	names, err := proc.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var pids []int32
	for _, name := range names {
		if pid, err := strconv.ParseInt(name, 10, 32); err == nil {
			pids = append(pids, int32(pid))
		}
	}
	return pids, nil
}

func watchJob(pid int) (int, error) { return unix.PidfdOpen(pid, 0) }

func killJob(fd int, _ int) error { return unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0) }
