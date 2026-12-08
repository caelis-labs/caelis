package windows

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/cmdsession"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
)

func TestRestrictedTokenPowerShellSelectionE2E(t *testing.T) {
	requireRestrictedExecutionConfigE2E(t)
	// A known installation setup can pin the expected major independently of
	// the resolver. Otherwise compare the sandbox routes to the actual Host run.
	version := os.Getenv("CAELIS_TEST_POWERSHELL_MAJOR")
	if version != "" && version != "5" && version != "7" {
		t.Fatalf("CAELIS_TEST_POWERSHELL_MAJOR = %q, want 5 or 7", version)
	}
	for _, route := range []string{"host", "sandbox", "background"} {
		t.Run(route, func(t *testing.T) {
			work := t.TempDir()
			for _, name := range []string{"pwsh.exe", "powershell.exe"} {
				if err := os.WriteFile(filepath.Join(work, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// A standalone layout inside the workspace is still ineligible even
			// when the Host PATH (as opposed to the request PATH) includes it.
			if err := os.WriteFile(filepath.Join(work, "pwsh.runtimeconfig.json"), []byte(`{"runtimeOptions":{"tfm":"net10.0"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			path := work + ";" + os.Getenv("PATH")
			t.Setenv("PATH", path)
			req := sandbox.CommandRequest{
				Command: `$ErrorActionPreference = 'Stop'; $captured = cmd.exe /d /c 'echo native capture'; & { param($text) "$($PSVersionTable.PSVersion.Major)|$text|$captured" } '中文 空格'; Add-Content -LiteralPath '.\runs.txt' -Value ran`,
				Dir:     work, Env: map[string]string{"PATH": path}, Timeout: 30 * time.Second,
			}
			if version == "7" {
				req.Command += ` && cmd.exe /d /c 'exit 37'`
			} else {
				req.Command += `; cmd.exe /d /c 'exit 37'`
			}
			var result sandbox.CommandResult
			var err error
			switch route {
			case "host":
				rt, err := host.New(host.Config{CWD: work})
				if err != nil {
					t.Fatal(err)
				}
				defer closeRestrictedExecutionConfigRuntime(t, rt)
				result, err = rt.Run(t.Context(), req)
				if err == nil {
					t.Fatal("host Run() returned no exit error")
				}
			case "sandbox":
				rt, err := New(sandbox.Config{CWD: work, StateDir: t.TempDir(), WritableRoots: []string{work}})
				if err != nil {
					t.Fatal(err)
				}
				defer closeRestrictedExecutionConfigRuntime(t, rt)
				result, err = runRestrictedExecutionConfigCommand(t, rt, "run", req)
				if err == nil {
					t.Fatal("restricted Run() returned no exit error")
				}
			case "background":
				session := cmdsession.NewAsyncSession(cmdsession.AsyncSessionConfig{
					Command: req.Command, Dir: work, Env: append(os.Environ(), "PATH="+path), Timeout: req.Timeout,
				})
				defer session.Close()
				if err := session.Start(); err != nil {
					t.Fatal(err)
				}
				if _, err := session.Wait(t.Context()); err != nil {
					t.Fatal(err)
				}
				result, err = session.GetResult()
				if err != nil {
					t.Fatal(err)
				}
			}
			actual, output, _ := strings.Cut(strings.TrimSpace(result.Stdout), "|")
			if version == "" && route == "host" && (actual == "5" || actual == "7") {
				version = actual
			}
			t.Logf("%s executed PowerShell %s", route, actual)
			if version == "" || actual != version || result.ExitCode != 37 || output != "中文 空格|native capture" {
				t.Fatalf("%s command returned %+v, want PowerShell %s output and exit code 37", route, result, version)
			}
			data, err := os.ReadFile(filepath.Join(work, "runs.txt"))
			if err != nil || strings.TrimSpace(string(data)) != "ran" {
				t.Fatalf("side effect = %q, err = %v, want exactly one run", data, err)
			}
		})
	}
}
