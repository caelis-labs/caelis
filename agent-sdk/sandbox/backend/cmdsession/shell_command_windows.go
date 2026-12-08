//go:build windows

package cmdsession

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"
)

const createNoWindow = 0x08000000

func buildPlatformShellCommand(ctx context.Context, cfg AsyncSessionConfig) (*exec.Cmd, error) {
	if cfg.TTY {
		return nil, fmt.Errorf("tty mode is not supported by cmdsession on windows")
	}
	dir := cfg.Dir
	if dir == "" {
		dir = "."
	}
	cmd := winps.CommandContext(ctx, cfg.Command, winps.Options{SkipModulePrelude: true}, dir)
	configureHiddenConsole(cmd)
	return cmd, nil
}

func configureHiddenConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}
