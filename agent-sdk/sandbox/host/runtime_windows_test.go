//go:build windows

package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

func TestRuntimeRunWindowsDropsPowerShellWriteHostCLIXMLMirror(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	result, err := rt.Run(context.Background(), sandbox.CommandRequest{Command: `Write-Host "Done"`})
	if err != nil {
		t.Fatalf("Run() error = %v; stdout=%q stderr=%q", err, result.Stdout, result.Stderr)
	}
	merged := result.Stdout + result.Stderr
	if strings.Count(merged, "Done") != 1 {
		t.Fatalf("merged output = %q, want exactly one Done", merged)
	}
	if strings.Contains(merged, "#< CLIXML") || strings.Contains(merged, "<Objs") {
		t.Fatalf("merged output = %q, want CLIXML stripped", merged)
	}
}

func TestRuntimeStartWindowsDecodesPowerShellErrorCLIXML(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	session, err := rt.Start(context.Background(), sandbox.CommandRequest{Command: `Test-Path $null`})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	status, err := session.Wait(context.Background(), 30*time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatal("status.Running = true, want false")
	}
	result, _ := session.Result(context.Background())
	merged := result.Stdout + result.Stderr
	if !strings.Contains(merged, "Test-Path") {
		t.Fatalf("merged output = %q, want decoded PowerShell error text", merged)
	}
	if strings.Contains(merged, "#< CLIXML") || strings.Contains(merged, "<Objs") {
		t.Fatalf("merged output = %q, want CLIXML stripped", merged)
	}
}

func TestHostSessionTerminatePublishesTerminalBeforeReturn(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	session, err := rt.Start(context.Background(), sandbox.CommandRequest{
		Command: "Start-Sleep -Seconds 30",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := session.Terminate(ctx); err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	status, err := session.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.Running {
		t.Fatalf("Status() after Terminate = %+v, want terminal publication", status)
	}
	if status.ExitCode != -1 {
		t.Fatalf("Status().ExitCode after Terminate = %d, want -1 cancellation sentinel", status.ExitCode)
	}
}

func TestHostSessionOutputCallbackCanTerminateWithoutDeadlock(t *testing.T) {
	t.Parallel()

	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	ready := make(chan struct{})
	callbackStarted := make(chan struct{})
	callbackDone := make(chan error, 1)
	var callbackOnce sync.Once
	var session sandbox.Session
	session, err = rt.Start(context.Background(), sandbox.CommandRequest{
		Command: "Write-Output 'stop'; Start-Sleep -Seconds 30",
		OnOutput: func(chunk sandbox.OutputChunk) {
			if chunk.Stream != "stdout" || !strings.Contains(chunk.Text, "stop") {
				return
			}
			callbackOnce.Do(func() { close(callbackStarted) })
			<-ready
			callbackDone <- session.Terminate(context.Background())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The callback can proceed once Start has assigned the session handle.
	close(ready)
	select {
	case <-callbackStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("output callback did not start")
	}

	select {
	case err := <-callbackDone:
		if err != nil {
			t.Fatalf("Terminate() from output callback error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Terminate() from output callback deadlocked")
	}
	status, err := session.Wait(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if status.Running {
		t.Fatalf("Status() after callback termination = %+v, want terminal", status)
	}
}

// The child inherits the shell's output handles. Killing only the shell
// leaves the reader blocked even though the root wait has returned.
func TestHostSessionCancelDrainsWindowsPipeWriters(t *testing.T) {
	rt, err := New(Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	session, err := rt.Start(ctx, sandbox.CommandRequest{Command: `
 $ErrorActionPreference = 'Stop'
 $child = Start-Process -FilePath "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe" -ArgumentList '-NoProfile -NonInteractive -Command Start-Sleep -Seconds 60' -NoNewWindow -PassThru
 [Console]::WriteLine("started $PID $($child.Id)")
 $child.WaitForExit()
 `})
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	var cursor sandbox.OutputCursor
	for !bytes.Contains(out, []byte("\n")) {
		observed, err := session.AwaitOutput(ctx, cursor)
		if err != nil || !observed.Status.Running {
			result, cause := session.Result(ctx)
			t.Fatalf("awaiting child = %+v, %v, result=%+v, %v", observed, err, result, cause)
		}
		cursor = observed.Cursor
		out, _, _, _, err = session.ReadOutput(ctx, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	var root, child uint32
	if _, err := fmt.Sscanf(string(out), "started %d %d", &root, &child); err != nil || root == 0 || child == 0 || root == child {
		t.Fatalf("process marker %q: %v", out, err)
	}
	handles := make([]windows.Handle, 0, 2)
	for _, pid := range []uint32{root, child} {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = windows.CloseHandle(h) }()
		if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
			t.Fatalf("process %d before cancel: %#x, %v", pid, event, err)
		}
		handles = append(handles, h)
	}
	if err := session.Terminate(ctx); err != nil && !errors.Is(err, sandbox.ErrSessionExitPending) {
		t.Fatal(err)
	}
	status, err := session.Wait(ctx, 10*time.Second)
	if err != nil || status.Running || status.Outcome != sandbox.SessionOutcomeCancelled || status.ExitCode != -1 {
		t.Fatalf("wait = %+v, %v", status, err)
	}
	for _, h := range handles {
		if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != windows.WAIT_OBJECT_0 {
			t.Fatalf("terminal before process exit: %#x, %v", event, err)
		}
	}
	reopened, err := rt.OpenSessionRef(session.Ref())
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := reopened.Result(ctx)
	if !errors.Is(err, context.Canceled) || result.ExitCode != -1 || result.Stdout != string(out) {
		t.Fatalf("original result=%+v, %v", result, err)
	}
}
