//go:build windows

package windows

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/win32"
	"golang.org/x/sys/windows"
)

var restrictedTokenProbe = sync.OnceValue(probeRestrictedToken)

// Probe verifies a write-restricted process can launch and exit inside a Job.
// It uses no workspace, ACL changes, or user-supplied command.
func Probe() error { return restrictedTokenProbe() }

func probeRestrictedToken() error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	sid, err := win32.CurrentProcessUserSID()
	if err != nil {
		return err
	}
	token, err := win32.RestrictedCurrentProcessTokenWithSIDs([]string{sid})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.Command(filepath.Join(system, "cmd.exe"), "/d", "/c", "exit", "0")
	cmd.Dir = system
	cmd.Env = os.Environ()
	_, err, _ = runAtomicJobProcess(ctx, cmd, token, nil, io.Discard, io.Discard, func() {}, true)
	if err != nil {
		return fmt.Errorf("probe Windows restricted token: %w", err)
	}
	return nil
}
