//go:build !windows

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/processtest"
)

func TestRuntimeStartWorkdirAndMissingInterpreter(t *testing.T) {
	workspace, target := t.TempDir(), t.TempDir()
	rt, err := New(Config{CWD: workspace})
	if err != nil {
		t.Fatal(err)
	}
	req := sandbox.CommandRequest{Command: "pwd -P", Dir: target}
	result, err := rt.Run(t.Context(), req)
	physical, pathErr := filepath.EvalSymlinks(target)
	if err != nil || pathErr != nil || strings.TrimSpace(result.Stdout) != physical {
		t.Fatalf("Run from another directory = %q, %v; want %q (%v)", result.Stdout, err, physical, pathErr)
	}

	req.Dir = "missing"
	_, err = rt.Start(t.Context(), req)
	if !errorcode.Is(err, errorcode.InvalidArgument) || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(workspace, req.Dir)) {
		t.Fatalf("Start with a missing relative workdir = %v", err)
	}

	missingShell := filepath.Join(workspace, "missing-shell")
	rt, err = New(Config{CWD: workspace, Execution: &sandbox.ExecutionConfig{Shell: sandbox.ShellConfig{Path: missingShell}}})
	if err != nil {
		t.Fatal(err)
	}
	req.Dir = target
	_, err = rt.Start(t.Context(), req)
	if !errors.Is(err, os.ErrNotExist) || errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), missingShell) {
		t.Fatalf("Start with a missing interpreter = %v", err)
	}
}

func TestRuntimeStartAndReopenSession(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	session, err := rt.Start(context.Background(), commandRequest("printf 'hello'; sleep 0.1; printf ' world'"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if got := session.Terminal().TerminalID; got == "" {
		t.Fatal("TerminalID = empty, want stable terminal anchor")
	}
	reopened, err := rt.OpenSession(session.Ref().SessionID)
	if err != nil {
		t.Fatalf("OpenSession() error = %v", err)
	}
	status, err := reopened.Wait(context.Background(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatalf("status.Running = true, want false")
	}
	result, err := reopened.Result(context.Background())
	if err != nil {
		t.Fatalf("Result() error = %v", err)
	}
	if got := result.Stdout; !strings.Contains(got, "hello world") {
		t.Fatalf("stdout = %q, want hello world", got)
	}
}

func TestRuntimeSessionClosesStdinForNonTTYCommand(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	session, err := rt.Start(context.Background(), commandRequest("if read line; then printf 'got:%s' \"$line\"; else printf 'stdin-eof'; fi; sleep 0.2"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	status, err := session.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.SupportsInput {
		t.Fatal("status.SupportsInput = true, want false")
	}
	if err := session.WriteInput(context.Background(), []byte("demo\n")); err == nil {
		t.Fatal("WriteInput() error = nil, want stdin rejection")
	}
	status, err = session.Wait(context.Background(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatalf("status.Running = true, want false")
	}
	result, err := session.Result(context.Background())
	if err != nil {
		t.Fatalf("Result() error = %v", err)
	}
	if got := result.Stdout; !strings.Contains(got, "stdin-eof") {
		t.Fatalf("stdout = %q, want stdin-eof", got)
	}
}

func TestRuntimeSupportsInteractiveTTY(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if !rt.Describe().Capabilities.TTY {
		t.Fatal("Describe().Capabilities.TTY = false, want true")
	}
	req := commandRequest("test -t 0 && IFS= read -r line && printf 'got:%s' \"$line\"")
	req.TTY = true
	session, err := rt.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start(TTY=true) error = %v", err)
	}
	status, err := session.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !status.SupportsInput {
		t.Fatalf("Status() = %+v, want SupportsInput=true", status)
	}
	if err := session.WriteInput(context.Background(), []byte("demo\n")); err != nil {
		t.Fatalf("WriteInput() error = %v", err)
	}
	status, err = session.Wait(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running || status.SupportsInput {
		t.Fatalf("terminal Status() = %+v, want no running input capability", status)
	}
	result, err := session.Result(context.Background())
	if err != nil {
		t.Fatalf("Result() error = %v", err)
	}
	if got := result.Stdout; !strings.Contains(got, "got:demo") {
		t.Fatalf("stdout = %q, want got:demo", got)
	}
	if result.Stderr != "" {
		t.Fatalf("stderr = %q, want tty output merged into stdout", result.Stderr)
	}
}

func TestRuntimeRunSupportsTTY(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	result, err := rt.Run(context.Background(), sandbox.CommandRequest{
		Command: "test -t 0 && stty raw -echo && value=$(dd bs=1 count=1 2>/dev/null) && printf 'got:%s' \"$value\"",
		TTY:     true,
		Stdin:   []byte("x"),
	})
	if err != nil {
		t.Fatalf("Run(TTY=true) error = %v; result=%+v", err, result)
	}
	if !strings.Contains(result.Stdout, "got:x") || result.Stderr != "" {
		t.Fatalf("Run(TTY=true) result = %+v, want merged got:x output", result)
	}
}

func TestRuntimeSessionReadOutputWithCursor(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	session, err := rt.Start(context.Background(), commandRequest("printf 'one'; sleep 0.05; printf 'two'"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	_, cursor1 := waitForStdoutContains(t, session, 0, "one")
	_, err = session.Wait(context.Background(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	stdout2, _, _, _, err := session.ReadOutput(context.Background(), cursor1, 0)
	if err != nil {
		t.Fatalf("ReadOutput(cursor1,0) error = %v", err)
	}
	if got := string(stdout2); !strings.Contains(got, "two") {
		t.Fatalf("stdout2 = %q, want two", got)
	}
}

func TestRuntimeWaitDrainsOutputBeforeCompletion(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	session, err := rt.Start(context.Background(), commandRequest("i=0; while [ $i -lt 2000 ]; do printf 'line-%04d\\n' \"$i\"; i=$((i+1)); done"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	status, err := session.Wait(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatalf("status.Running = true, want false")
	}
	result, err := session.Result(context.Background())
	if err != nil {
		t.Fatalf("Result() error = %v", err)
	}
	if got := result.Stdout; !strings.Contains(got, "line-0000\n") || !strings.Contains(got, "line-1999\n") {
		t.Fatalf("stdout missing drained output, len=%d tail=%q", len(got), tailString(got, 80))
	}
}

func TestRuntimeRunCapsCapturedOutput(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	result, err := rt.Run(context.Background(), commandRequest("printf 'start-marker\\n'; yes x | head -c 2097152; printf '\\nend-marker\\n'"))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(result.Stdout) > hostOutputCap {
		t.Fatalf("stdout len = %d, want <= %d", len(result.Stdout), hostOutputCap)
	}
	if !strings.Contains(result.Stdout, "end-marker") {
		t.Fatalf("stdout missing end marker, tail=%q", tailString(result.Stdout, 120))
	}
	if strings.Contains(result.Stdout, "start-marker") {
		t.Fatalf("stdout still contains early output, tail=%q", tailString(result.Stdout, 120))
	}
}

func TestRuntimeStartReadOutputCursorSurvivesCappedStream(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gatePath := filepath.Join(dir, "release")
	if err := syscall.Mkfifo(gatePath, 0600); err != nil {
		t.Fatalf("Mkfifo() error = %v", err)
	}
	// Open both ends so opening and releasing the gate cannot block the test.
	gate, err := os.OpenFile(gatePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	defer gate.Close()

	rt, err := New(Config{CWD: dir})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	// The tail must not be emitted until its preceding cursor has been read.
	session, err := rt.Start(context.Background(), commandRequest("head -c "+strconv.Itoa(hostOutputCap)+" /dev/zero && IFS= read -r release < release && printf 'tail-marker\\n'"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = session.Terminate(context.Background()) }()

	initial, cursor := waitForStdoutMarkerAtLeast(t, session, hostOutputCap)
	if len(initial) != hostOutputCap || cursor != int64(hostOutputCap) {
		t.Fatalf("initial stdout len = %d, cursor = %d, want both %d", len(initial), cursor, hostOutputCap)
	}
	if _, err := gate.WriteString("release\n"); err != nil {
		t.Fatalf("release gate error = %v", err)
	}
	status, err := session.Wait(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatal("status.Running = true, want false")
	}
	stdout, _, nextCursor, _, err := session.ReadOutput(context.Background(), cursor, 0)
	if err != nil {
		t.Fatalf("ReadOutput(%d,0) error = %v", cursor, err)
	}
	if got := string(stdout); !strings.Contains(got, "tail-marker") {
		t.Fatalf("stdout after cursor %d = %q, next cursor %d; want tail-marker", cursor, tailString(got, 120), nextCursor)
	}
	if nextCursor != cursor+int64(len("tail-marker\n")) {
		t.Fatalf("next stdout cursor = %d, want %d", nextCursor, cursor+int64(len("tail-marker\n")))
	}
	retained, _, total, _, err := session.ReadOutput(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("ReadOutput(0,0) error = %v", err)
	}
	if len(retained) != hostOutputCap || total != nextCursor {
		t.Fatalf("retained stdout len = %d, cursor = %d, want %d and %d", len(retained), total, hostOutputCap, nextCursor)
	}
}

func TestRuntimeStartCleansBackgroundProcessAfterShellExit(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	session, err := rt.Start(context.Background(), commandRequest("sleep 30 & printf 'bg:%s\\n' \"$!\"; exit 0"))
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = session.Terminate(context.Background()) }()
	status, err := session.Wait(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatalf("status.Running = true, want false")
	}
	result, err := session.Result(context.Background())
	if err != nil {
		t.Fatalf("Result() error = %v", err)
	}
	pid := parseBackgroundPID(t, result.Stdout)
	if err := processtest.WaitForExit(pid, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func waitForStdoutMarkerAtLeast(t *testing.T, session sandbox.Session, want int) ([]byte, int64) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		stdout, stderr, cursor, _, err := session.ReadOutput(context.Background(), 0, 0)
		if err != nil {
			t.Fatalf("ReadOutput(0,0) error = %v", err)
		}
		if cursor >= int64(want) {
			return stdout, cursor
		}
		if time.Now().After(deadline) {
			status, statusErr := session.Status(context.Background())
			t.Fatalf("stdout cursor = %d, want >= %d; status = %+v, status error = %v, stderr = %q", cursor, want, status, statusErr, tailString(string(stderr), 500))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForStdoutContains(t *testing.T, session sandbox.Session, marker int64, want string) ([]byte, int64) {
	t.Helper()

	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		stdout, _, cursor, _, err := session.ReadOutput(context.Background(), marker, 0)
		if err != nil {
			t.Fatalf("ReadOutput(%d,0) error = %v", marker, err)
		}
		if strings.Contains(string(stdout), want) {
			return stdout, cursor
		}
		if time.Now().After(deadline) {
			t.Fatalf("stdout = %q, want %s", string(stdout), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func parseBackgroundPID(t *testing.T, stdout string) int {
	t.Helper()
	for _, field := range strings.Fields(stdout) {
		if !strings.HasPrefix(field, "bg:") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(field, "bg:"))
		if err != nil {
			t.Fatalf("parse background pid from %q: %v", field, err)
		}
		return pid
	}
	t.Fatalf("stdout = %q, want bg pid", stdout)
	return 0
}

func tailString(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[len(value)-limit:]
}

func commandRequest(command string) sandbox.CommandRequest {
	return sandbox.CommandRequest{Command: command}
}
