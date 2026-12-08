//go:build !windows

package cmdsession

import (
	"context"
	"os/exec"
)

func buildPlatformShellCommand(ctx context.Context, cfg AsyncSessionConfig) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, "bash", "-lc", cfg.Command), nil
}
