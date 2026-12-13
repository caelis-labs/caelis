//go:build windows

package host

import (
	"context"
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winproc"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"
)

const createNoWindow = 0x08000000

func newShellCommand(ctx context.Context, command string, interactive bool, _ *sandbox.ExecutionConfig, workspace, dir string) *exec.Cmd {
	cmd := winps.CommandContext(ctx, command, winps.Options{Interactive: interactive, SkipModulePrelude: true}, workspace, dir)
	configureHiddenConsole(cmd)
	return cmd
}

func hostTTYSupported() bool { return true }

func startHostProcess(cmd *exec.Cmd, tty bool) (hostProcess, error) {
	if cmd.Err != nil {
		return hostProcess{}, cmd.Err
	}
	if tty {
		p, err := winproc.StartConPTY(winproc.ConPTYConfig{
			Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env,
		})
		if err != nil {
			return hostProcess{}, err
		}
		return hostProcess{
			stdin: p.Input(), stdout: p.Output(), wait: p.Wait,
			terminate: func() error { return p.TerminateRoot(uint32(windows.ERROR_CANCELLED)) },
			drain: func() error {
				defer p.CloseAfterExit()
				return p.DrainJob(context.Background())
			},
		}, nil
	}

	// Descendants can inherit both pipe writers. Contain them at creation
	// so root exit can drain the Job before the readers wait for EOF.
	p, err := winproc.StartJobProcess(winproc.JobProcessConfig{
		Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env,
	})
	if err != nil {
		return hostProcess{}, err
	}
	return hostProcess{
		stdout: p.Stdout(), stderr: p.Stderr(), wait: p.WaitRoot,
		terminate: func() error { return p.TerminateRoot(uint32(windows.ERROR_CANCELLED)) },
		drain: func() error {
			if err := p.DrainAndClose(context.Background()); err != nil {
				return errors.Join(err, p.CloseJob())
			}
			return nil
		},
	}, nil
}

func hostKilled(code int, _ error) bool { return code == int(windows.ERROR_CANCELLED) }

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
