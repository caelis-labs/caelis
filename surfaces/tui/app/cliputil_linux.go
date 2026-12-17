package tuiapp

import (
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

func runClipboardWriter(cmd *exec.Cmd) (string, error) {
	// xclip and wl-copy fork a selection owner that inherits stderr. A Go
	// buffer makes Run wait for pipe EOF until the next copy. An anonymous
	// file lets the owner keep writing diagnostics after we return.
	fd, err := unix.MemfdCreate("clipboard-stderr", unix.MFD_CLOEXEC)
	if err != nil {
		return "", err
	}
	stderr := os.NewFile(uintptr(fd), "clipboard-stderr")
	defer stderr.Close()
	cmd.Stderr = stderr
	// Bound the stdin pump if a failed helper leaves a reader behind.
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Run(); err != nil {
		var buf [4096]byte
		n, _ := stderr.ReadAt(buf[:], 0)
		return string(buf[:n]), err
	}
	return "", nil
}
