//go:build !windows

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/creack/pty"
)

const (
	hostTTYColumns = 80
	hostTTYRows    = 24
)

func newShellCommand(ctx context.Context, command string, _ bool, cfg *sandbox.ExecutionConfig, _, _ string) *exec.Cmd {
	path, args := sandbox.ShellArgs(cfg, command)
	return exec.CommandContext(ctx, path, args...)
}

func hostTTYSupported() bool { return true }

func startHostProcess(cmd *exec.Cmd, tty bool) (hostProcess, error) {
	proc := hostProcess{
		wait: func() (int, error) {
			err := cmd.Wait()
			return cmd.ProcessState.ExitCode(), err
		},
		terminate: func() error {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
				return cmd.Process.Kill()
			}
			return nil
		},
		drain: func() error {
			// A child can keep the terminal or a pipe open past root exit.
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		},
	}
	if tty {
		terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: hostTTYColumns, Rows: hostTTYRows})
		if err != nil {
			return hostProcess{}, fmt.Errorf("impl/sandbox/host: start tty: %w", err)
		}
		proc.stdin, proc.stdout = terminal, terminal
		return proc, nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return hostProcess{}, fmt.Errorf("impl/sandbox/host: create stdout pipe: %w", err)
	}
	defer stdoutWriter.Close()
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		return hostProcess{}, fmt.Errorf("impl/sandbox/host: create stderr pipe: %w", err)
	}
	defer stderrWriter.Close()
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		return hostProcess{}, err
	}
	proc.stdout, proc.stderr = stdout, stderr
	return proc, nil
}

func hostKilled(_ int, err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	return ok && status.Signal() == syscall.SIGKILL
}
