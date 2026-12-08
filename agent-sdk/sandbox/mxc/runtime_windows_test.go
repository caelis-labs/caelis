//go:build windows

package mxc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

func TestMain(m *testing.M) {
	if code, handled := RunHelper(os.Args[1:]); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestProtectedAliases(t *testing.T) {
	work := t.TempDir()
	git := filepath.Join(work, ".git")
	if err := os.Mkdir(git, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(git, "HEAD")
	alias := filepath.Join(work, "metadata")
	if err := os.WriteFile(file, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, alias); err != nil {
		t.Fatal(err)
	}
	r := runtimeState{cfg: sandbox.Config{CWD: work, WritableRoots: []string{work}}}
	p, err := r.filesystemPlan(work, sandbox.Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range r.filesystemRequest(work, p).ReadOnly {
		if strings.EqualFold(path, alias) {
			return
		}
	}
	t.Fatalf("MXC policy omitted the existing metadata alias %q", alias)
}

func TestNativeProcessContainer(t *testing.T) {
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_MXC_NATIVE=1 on a supported Windows host with the embedded SDK")
	}
	work := t.TempDir()
	outside := t.TempDir()
	git := filepath.Join(work, ".git")
	if err := os.Mkdir(git, 0o700); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(git, "HEAD")
	if err := os.WriteFile(protected, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(sandbox.Config{CWD: work, StateDir: t.TempDir(), WritableRoots: []string{work}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if got := sandbox.SelectionStatus(rt).ResolvedBackend; got != sandbox.BackendWindowsMXC {
		t.Fatalf("resolved backend = %s", got)
	}
	if err := rt.FileSystem().WriteFile(protected, []byte("changed"), 0o600); err == nil {
		t.Fatal("file tool wrote protected Git metadata")
	}
	result, err := rt.Run(ctx, sandbox.CommandRequest{
		Command: `$ErrorActionPreference='Stop'; $from = Join-Path $PWD 'writable.tmp'; Set-Content -LiteralPath $from -Value yes; Move-Item -LiteralPath $from -Destination (Join-Path $PWD 'writable.txt'); ` +
			`try { Set-Content -LiteralPath '.git\HEAD' -Value changed; exit 12 } catch { 'git-readonly' }; ` +
			`try { Set-Content -LiteralPath '` + strings.ReplaceAll(filepath.Join(outside, "external.txt"), "'", "''") + `' -Value denied; exit 13 } catch { 'workspace-boundary' }; ` +
			`$captured = cmd.exe /d /c 'echo native-capture'; Write-Output $captured; "pwsh=$($PSVersionTable.PSVersion)"; exit 37`,
	})
	if result.ExitCode != 37 || !sandbox.IsCommandExit(err) || !strings.Contains(result.Stdout, "git-readonly") ||
		!strings.Contains(result.Stdout, "workspace-boundary") || !strings.Contains(result.Stdout, "native-capture") {
		t.Fatalf("Run returned %+v, %v", result, err)
	}
	if version := os.Getenv("CAELIS_TEST_MXC_POWERSHELL"); version != "" && !strings.Contains(result.Stdout, "pwsh="+version) {
		t.Fatalf("MXC did not run PowerShell %s: %s", version, result.Stdout)
	}
	if data, err := os.ReadFile(protected); err != nil || string(data) != "protected" {
		t.Fatalf("protected Git data = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(work, "writable.txt")); err != nil {
		t.Fatal(err)
	}
	s, err := rt.Start(ctx, sandbox.CommandRequest{Command: `'ready'; $inputLine = Read-Host; "received=$inputLine"; Start-Sleep -Seconds 30`, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	resume, err := rt.OpenSessionRef(s.Ref())
	if err != nil || resume.Ref() != s.Ref() {
		t.Fatalf("OpenSessionRef: %v", err)
	}
	waitForOutput(t, ctx, resume, "ready")
	if err := resume.WriteInput(ctx, []byte("caelis-input\r")); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, ctx, resume, "received=caelis-input")
	if err := resume.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := resume.Status(ctx)
	if err != nil || status.Running {
		t.Fatalf("Terminate: %+v, %v", status, err)
	}
}

func waitForOutput(t *testing.T, ctx context.Context, s sandbox.Session, want string) {
	t.Helper()
	var cursor sandbox.OutputCursor
	var output strings.Builder
	for {
		out, _, next, _, err := s.ReadOutput(ctx, cursor.Stdout, 0)
		if err != nil {
			t.Fatal(err)
		}
		output.Write(out)
		if strings.Contains(output.String(), want) {
			return
		}
		cursor.Stdout = next
		update, err := s.AwaitOutput(ctx, cursor)
		if err != nil || !update.Status.Running && update.Cursor.Stdout == cursor.Stdout {
			result, resultErr := s.Result(ctx)
			t.Fatalf("waiting for %q in %q: %v, result=%+v, %v", want, output.String(), err, result, resultErr)
		}
		cursor.Stderr = update.Cursor.Stderr
	}
}
