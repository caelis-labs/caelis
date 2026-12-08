//go:build !windows

package windows

import (
	"fmt"
	"runtime"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

// PowerShellExecutable returns an unsupported-platform error outside Windows.
func PowerShellExecutable(_ ...string) (string, error) {
	return "", fmt.Errorf("PowerShell selection requires Windows")
}

func newRuntime(cfg Config) (sandbox.Runtime, error) {
	_ = cfg
	return nil, fmt.Errorf("impl/sandbox/windows: Windows restricted-token sandbox backend is only supported on windows (current=%s)", runtime.GOOS)
}
