//go:build darwin || linux

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/processtest"
)

func TestHostCancelOwnsOnlyItsShellJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, "gate")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	gate, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	rt, err := New(Config{CWD: dir, BaseEnv: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()

	// Identical commands share a directory and gate. The separate job
	// redirects both writers, so pipe EOF alone cannot prove its exit.
	start := func() (sandbox.Session, int, int) {
		t.Helper()
		s, err := rt.Start(ctx, sandbox.CommandRequest{Command: `set -m
(read -t 10 permit <gate && exit 7) >/dev/null 2>&1 &
printf '%s %s\n' "$$" "$!"
wait "$!"`})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AwaitOutput(ctx, sandbox.OutputCursor{}); err != nil {
			t.Fatal(err)
		}
		out, stderr, _, _, err := s.ReadOutput(ctx, 0, 0)
		var root, child int
		if n, _ := fmt.Sscanf(string(out), "%d %d", &root, &child); n != 2 || root <= 1 || child <= 1 || err != nil {
			t.Fatalf("job marker = %q, %q, %v", out, stderr, err)
		}
		if pg, err := unix.Getpgid(child); err != nil || pg != child || pg == root {
			t.Fatalf("child %d group = %d, root = %d, %v", child, pg, root, err)
		}
		return s, root, child
	}
	target, root, child := start()
	control, _, _ := start()
	if err := target.Terminate(ctx); err != nil && !errors.Is(err, sandbox.ErrSessionExitPending) {
		t.Fatal(err)
	}
	status, err := target.Wait(ctx, 5*time.Second)
	if err != nil || status.Running || status.Outcome != sandbox.SessionOutcomeCancelled {
		t.Fatalf("cancel = %+v, %v", status, err)
	}
	for _, pid := range []int{root, child} {
		if err := processtest.WaitForExit(pid, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gate.WriteString("release\n"); err != nil {
		t.Fatal(err)
	}
	status, err = control.Wait(ctx, 5*time.Second)
	if err != nil || status.Running || status.ExitCode != 7 || status.Outcome != "" {
		t.Fatalf("unrelated command = %+v, %v", status, err)
	}
}

// A real root exit is insufficient when membership or exit cannot be verified.
func TestHostCancelUnconfirmedJobKeepsDiagnostic(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rt, err := New(Config{CWD: t.TempDir(), BaseEnv: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	session, err := rt.Start(ctx, sandbox.CommandRequest{Command: "printf ready; exec /bin/sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.AwaitOutput(ctx, sandbox.OutputCursor{}); err != nil {
		t.Fatal(err)
	}
	missing := errors.New("job exit notification unavailable")
	s := session.(*hostSession)
	s.mu.Lock()
	s.process.drain = func() error { return missing }
	s.mu.Unlock()
	if err := s.Terminate(ctx); err != nil && !errors.Is(err, sandbox.ErrSessionExitPending) {
		t.Fatal(err)
	}
	original, err := rt.OpenSession(s.Ref().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	status, err := original.Wait(ctx, 5*time.Second)
	result, resultErr := original.Result(ctx)
	if err != nil || status.Running || status.Outcome != sandbox.SessionOutcomeUnknown || !errors.Is(resultErr, missing) || result.Stdout != "ready" {
		t.Fatalf("unconfirmed job: %+v, %v, %+v, %v", status, err, result, resultErr)
	}
}
