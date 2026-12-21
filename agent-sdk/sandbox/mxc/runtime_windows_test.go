//go:build windows

package mxc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows"
	winapi "golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	args := os.Args[1:]
	if len(args) == 4 && args[0] == helperArgument {
		if log := os.Getenv("CAELIS_TEST_MXC_PROBE_LOG"); args[1] == "probe" && log != "" {
			file, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
			if err != nil {
				os.Exit(2)
			}
			_, err = file.WriteString("probe\n")
			if file.Close() != nil || err != nil {
				os.Exit(2)
			}
		}
		if args[1] == "run" {
			state := filepath.Dir(filepath.Dir(args[3]))
			if _, err := os.Stat(filepath.Join(state, "reject-mxc-prepare")); err == nil {
				raw, _ := json.Marshal(receipt{ExitCode: -1, Error: "injected ProcessContainer preparation failure"})
				if os.WriteFile(args[3], raw, 0o600) != nil {
					os.Exit(2)
				}
				os.Exit(0)
			}
		}
	}
	if code, handled := RunHelper(args); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestInvalidCommandWorkDir(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := runtimeState{cfg: sandbox.Config{CWD: work}}
	for _, dir := range []string{"missing", "file", filepath.Join("file", "child")} {
		for _, tty := range []bool{false, true} {
			req := sandbox.CommandRequest{Command: "exit 0", Dir: dir, TTY: tty}
			result, err := r.Run(context.Background(), req)
			if !errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), fmt.Sprintf("%q", filepath.Join(work, dir))) || result.Backend != sandbox.BackendWindowsMXC || result.ExitCode != -1 {
				t.Fatalf("Run(%q, TTY=%v) = %+v, %v", dir, tty, result, err)
			}
			session, err := r.Start(context.Background(), req)
			if session != nil || !errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), fmt.Sprintf("%q", filepath.Join(work, dir))) {
				t.Fatalf("Start(%q, TTY=%v) = %v, %v", dir, tty, session, err)
			}
		}
	}
	fs := filesystemRequest{Denied: []string{filepath.Join(work, "hidden")}}
	if err := fs.validateCommandWorkDir(filepath.Join(work, "hidden", "missing")); err != nil {
		t.Fatalf("denied workdir bypassed native reporting: %v", err)
	}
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
	aliasPath, err := filepath.EvalSymlinks(alias)
	if err != nil {
		t.Fatal(err)
	}
	// Normalize Windows path spelling while keeping the hardlink directory
	// entry distinct from the original .git/HEAD entry.
	hasAlias := func(paths []string) bool {
		for _, path := range paths {
			resolved, err := filepath.EvalSymlinks(path)
			if err == nil && strings.EqualFold(resolved, aliasPath) {
				return true
			}
		}
		return false
	}
	check := func(t *testing.T, work string) {
		t.Helper()
		r := runtimeState{cfg: sandbox.Config{CWD: work, WritableRoots: []string{strings.ToUpper(work)}}}
		probe, err := r.filesystemPlan(work, sandbox.Constraints{}, true)
		if err != nil {
			t.Fatal(err)
		}
		if hasAlias(probe.ReadOnlySubpaths) {
			t.Fatal("workspace probe included a supplemental hardlink alias")
		}
		p, err := r.filesystemPlan(work, sandbox.Constraints{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if readOnly := r.filesystemRequest(work, p).ReadOnly; !hasAlias(readOnly) {
			t.Fatalf("MXC read-only paths %q omitted the metadata alias %q", readOnly, aliasPath)
		}
	}
	t.Run("long workspace path", func(t *testing.T) {
		check(t, filepath.Dir(aliasPath))
	})
	t.Run("8.3 workspace path", func(t *testing.T) {
		name, err := winapi.UTF16PtrFromString(work)
		if err != nil {
			t.Fatal(err)
		}
		var buffer [32768]uint16
		n, err := winapi.GetShortPathName(name, &buffer[0], uint32(len(buffer)))
		if err != nil || n == 0 || n >= uint32(len(buffer)) {
			t.Skipf("8.3 workspace path unavailable: %v", err)
		}
		short := winapi.UTF16ToString(buffer[:n])
		if strings.EqualFold(short, filepath.Dir(aliasPath)) {
			t.Skip("workspace has no distinct 8.3 spelling")
		}
		check(t, short)
	})
}

func TestPassiveRuntimeDefersWorkspaceMetadataDiscovery(t *testing.T) {
	work, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("malformed gitdir pointer"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runtimeState{cfg: sandbox.Config{
		CWD: work, StateDir: state, WritableRoots: []string{work}, SkipAvailabilityProbe: true,
	}}
	defer func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := r.initialize(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.filesystemPlan(work, sandbox.Constraints{}, false); err == nil {
		t.Fatal("command policy ignored malformed workspace metadata")
	}
}

func TestNativeProcessContainer(t *testing.T) {
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_MXC_NATIVE=1 on a supported Windows host with the embedded SDK")
	}
	probeLog := filepath.Join(t.TempDir(), "probe.log")
	t.Setenv("CAELIS_TEST_MXC_PROBE_LOG", probeLog)
	if err := Probe(); err != nil {
		t.Fatal(err)
	}
	work, outside, store, authority := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	quote := func(path string) string { return "'" + strings.ReplaceAll(path, "'", "''") + "'" }
	outsideFile := filepath.Join(outside, "external.txt")
	configuredReadOnly := filepath.Join(work, "readonly.txt")
	explicitHidden := filepath.Join(work, "hidden")
	if err := os.Mkdir(explicitHidden, 0o700); err != nil {
		t.Fatal(err)
	}
	hiddenFiles := []string{filepath.Join(store, "fixture.txt"), filepath.Join(authority, "fixture.txt"), filepath.Join(explicitHidden, "fixture.txt")}
	for _, path := range append([]string{outsideFile, configuredReadOnly}, hiddenFiles...) {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := filepath.Join(work, ".git")
	if err := os.WriteFile(git, []byte("malformed gitdir pointer"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(sandbox.Config{CWD: work, StateDir: store, HostAuthorityDir: authority,
		WritableRoots: []string{work}, ReadOnlySubpaths: []string{configuredReadOnly}})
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
	if _, err := rt.Run(ctx, sandbox.CommandRequest{Command: "exit 0"}); err == nil || !strings.Contains(err.Error(), "git metadata pointer") {
		t.Fatalf("real command policy error = %v, want Git metadata error after successful activation", err)
	}
	if rt.FileSystem() != nil {
		t.Fatal("file tool policy ignored malformed Git metadata")
	}
	if err := os.Remove(git); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(git, 0o700); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(git, "HEAD")
	if err := os.WriteFile(protected, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := rt.FileSystem()
	if fs == nil {
		t.Fatal("file tool policy is unavailable for valid Git metadata")
	}
	if err := fs.WriteFile(protected, []byte("changed"), 0o600); err == nil {
		t.Fatal("file tool wrote protected Git metadata")
	}
	if data, err := fs.ReadFile(outsideFile); err != nil || string(data) != "fixture" {
		t.Fatalf("file tool ambient read = %q, %v", data, err)
	}
	if _, err := fs.ReadFile(hiddenFiles[0]); err == nil {
		t.Fatal("file tool read protected Host Store data")
	}
	result, err := rt.Run(ctx, sandbox.CommandRequest{
		Constraints: sandbox.Constraints{PathRules: []sandbox.PathRule{{Path: explicitHidden, Access: sandbox.PathAccessHidden}}},
		Command: `$ErrorActionPreference='Stop'; $from = Join-Path $PWD 'writable.tmp'; Set-Content -LiteralPath $from -Value yes; Move-Item -LiteralPath $from -Destination (Join-Path $PWD 'writable.txt'); ` +
			`try { Set-Content -LiteralPath '.git\HEAD' -Value changed; exit 12 } catch { 'git-readonly' }; ` +
			`if ((Get-Content -LiteralPath ` + quote(outsideFile) + `) -ne 'fixture') { exit 13 }; ` +
			`try { Set-Content -LiteralPath ` + quote(outsideFile) + ` -Value denied; exit 14 } catch { 'workspace-boundary' }; ` +
			`try { Set-Content -LiteralPath ` + quote(configuredReadOnly) + ` -Value denied; exit 15 } catch { 'configured-readonly' }; ` +
			`foreach ($path in @(` + quote(hiddenFiles[0]) + `,` + quote(hiddenFiles[1]) + `,` + quote(hiddenFiles[2]) + `)) { try { Get-Content -LiteralPath $path; exit 16 } catch { } }; ` +
			`Set-Content -LiteralPath (Join-Path $env:TEMP 'mxc-scratch.txt') -Value yes; ` +
			`$captured = cmd.exe /d /c 'echo native-capture'; Write-Output $captured; "pwsh=$($PSVersionTable.PSVersion)"; exit 37`,
	})
	if result.Backend != sandbox.BackendWindowsMXC || result.ExitCode != 37 || !sandbox.IsCommandExit(err) || !strings.Contains(result.Stdout, "git-readonly") ||
		!strings.Contains(result.Stdout, "workspace-boundary") || !strings.Contains(result.Stdout, "configured-readonly") || !strings.Contains(result.Stdout, "native-capture") {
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
	ignoredInput := bytes.Repeat([]byte("x"), 256*1024)
	for _, tc := range []struct {
		command string
		exit    int
	}{
		{`'stdin was not needed'; exit 0`, 0},
		{`'stdin was not needed'; exit 19`, 19},
	} {
		result, err := rt.Run(ctx, sandbox.CommandRequest{Command: tc.command, Stdin: ignoredInput})
		if result.ExitCode != tc.exit || !strings.Contains(result.Stdout, "stdin was not needed") ||
			(tc.exit == 0 && err != nil) || (tc.exit != 0 && !sandbox.IsCommandExit(err)) {
			t.Fatalf("command that ignores stdin: %+v, %v, want exit %d", result, err, tc.exit)
		}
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
	checkWorkspaceFallback(t, ctx)
	if data, err := os.ReadFile(probeLog); err != nil || string(data) != "probe\n" {
		t.Fatalf("host discovery ran more or less than once: %q, %v", data, err)
	}
}

func checkWorkspaceFallback(t *testing.T, ctx context.Context) {
	t.Helper()
	authority := t.TempDir()
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "reject-mxc-prepare"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := windows.Probe(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		state string
		want  sandbox.Backend
	}{{state, sandbox.BackendWindows}, {t.TempDir(), sandbox.BackendWindowsMXC}} {
		work := t.TempDir()
		rt, err := sandbox.New(sandbox.Config{CWD: work, StateDir: tc.state, HostAuthorityDir: authority,
			WritableRoots: []string{work}, BackendCandidates: []sandbox.Backend{sandbox.BackendWindowsMXC, sandbox.BackendWindows}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		selected := sandbox.SelectionStatus(rt)
		if selected.ResolvedBackend != tc.want || (tc.want == sandbox.BackendWindows && !strings.Contains(selected.FallbackReason, "injected")) {
			t.Fatalf("workspace resolved %+v, want %s", selected, tc.want)
		}
		result, err := rt.Run(ctx, sandbox.CommandRequest{Command: "'once' | Add-Content -LiteralPath 'effect.txt'; exit 7"})
		data, readErr := os.ReadFile(filepath.Join(work, "effect.txt"))
		if result.Backend != tc.want || result.ExitCode != 7 || !sandbox.IsCommandExit(err) || readErr != nil || strings.TrimSpace(string(data)) != "once" {
			t.Fatalf("exit and once-only effect: %+v, %v, %q, %v", result, err, data, readErr)
		}
	}
}

type cancelBeforeLaunch struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (ctx *cancelBeforeLaunch) Err() error {
	ctx.checks++
	if ctx.checks == 2 {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func TestStartRechecksCancellationBeforeHelper(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	work := t.TempDir()
	r := runtimeState{cfg: sandbox.Config{CWD: work}, private: t.TempDir(), helper: "must-not-launch"}
	s, err := r.start(&cancelBeforeLaunch{Context: ctx, cancel: cancel}, sandbox.CommandRequest{Command: "exit 0"}, launchRun)
	if s != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled launch returned %v and %v", s, err)
	}
	public, err := r.Start(ctx, sandbox.CommandRequest{Command: "exit 0"})
	if public != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("public Start returned a live interface or unexpected error: %v, %v", public, err)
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
