//go:build darwin

package seatbelt

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

func TestSandboxedCommandTTYSmoke(t *testing.T) {
	if os.Getenv("CAELIS_MACOS_SANDBOX_SMOKE_E2E") != "1" {
		t.Skip("set CAELIS_MACOS_SANDBOX_SMOKE_E2E=1 to run the macOS seatbelt smoke test")
	}
	workspace := t.TempDir()
	rt, err := New(sandbox.Config{CWD: workspace})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	constraints := sandbox.Constraints{
		Route: sandbox.RouteSandbox, Backend: sandbox.BackendSeatbelt,
		Permission: sandbox.PermissionWorkspaceWrite, Network: sandbox.NetworkDisabled,
	}

	missing := filepath.Join(workspace, "missing")
	if _, err := rt.Start(ctx, sandbox.CommandRequest{Command: "pwd", Dir: missing, Constraints: constraints}); !errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("Start with a missing workdir = %v", err)
	}
	nonTTY, err := rt.Start(ctx, sandbox.CommandRequest{
		Command: "if IFS= read -r line; then printf unexpected; else printf stdin-eof; fi",
		Dir:     workspace, Constraints: constraints,
	})
	if err != nil {
		t.Fatalf("Start(non-TTY) error = %v", err)
	}
	status, err := nonTTY.Wait(ctx, 5*time.Second)
	if err != nil || status.Running || status.SupportsInput {
		t.Fatalf("non-TTY Wait() = %+v, %v", status, err)
	}
	nonTTYResult, err := nonTTY.Result(ctx)
	if err != nil || !strings.Contains(nonTTYResult.Stdout, "stdin-eof") {
		t.Fatalf("non-TTY Result() = %+v, %v", nonTTYResult, err)
	}

	ttySession, err := rt.Start(ctx, sandbox.CommandRequest{
		Command: "test -t 0 && stty raw -echo && value=$(dd bs=1 count=1 2>/dev/null) && printf 'got:%s' \"$value\"",
		Dir:     workspace, TTY: true, Constraints: constraints,
	})
	if err != nil {
		t.Fatalf("Start(TTY=true) error = %v", err)
	}
	status, err = ttySession.Status(ctx)
	if err != nil || !status.SupportsInput {
		t.Fatalf("TTY Status() = %+v, %v", status, err)
	}
	if err := ttySession.WriteInput(ctx, []byte("x")); err != nil {
		t.Fatalf("TTY WriteInput() error = %v", err)
	}
	status, err = ttySession.Wait(ctx, 5*time.Second)
	if err != nil || status.Running || status.SupportsInput {
		t.Fatalf("TTY Wait() = %+v, %v", status, err)
	}
	ttyResult, err := ttySession.Result(ctx)
	if err != nil || !strings.Contains(ttyResult.Stdout, "got:x") || ttyResult.Stderr != "" {
		t.Fatalf("TTY Result() = %+v, %v", ttyResult, err)
	}
}

func TestSeatbeltNativeProbe(t *testing.T) {
	if os.Getenv("CAELIS_MACOS_SANDBOX_SMOKE_E2E") != "1" {
		t.Skip("set CAELIS_MACOS_SANDBOX_SMOKE_E2E=1 to run the macOS seatbelt smoke test")
	}
	runner := &seatbeltRunner{
		execCommand: exec.CommandContext,
		lookPath:    exec.LookPath,
		goos:        "darwin",
		cfg:         sandbox.NormalizeConfig(sandbox.Config{CWD: t.TempDir()}),
	}
	if err := runner.probe(context.Background()); err != nil {
		t.Fatalf("native probe error = %v", err)
	}
	writeRoot := t.TempDir()
	runner.cfg.ResourceLimits = &sandbox.ResourceLimits{WritePaths: []string{writeRoot}, Network: sandbox.NetworkDisabled}
	if err := runner.probe(context.Background()); err != nil {
		t.Fatalf("native resource-limits probe error = %v", err)
	}
}
