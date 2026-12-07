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
	executable, err := PowerShellExecutable()
	if err != nil {
		t.Fatal(err)
	}
	version := "5"
	if filepath.Base(executable) == "pwsh.exe" {
		version = "7"
	}
	t.Logf("selected PowerShell %s at %s", version, executable)
	for _, route := range []string{"host", "sandbox", "background"} {
		t.Run(route, func(t *testing.T) {
			work := t.TempDir()
			for _, name := range []string{"pwsh.exe", "powershell.exe"} {
				if err := os.WriteFile(filepath.Join(work, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path := work + ";" + os.Getenv("PATH")
			req := sandbox.CommandRequest{
				Command: `$ErrorActionPreference = 'Stop'; $captured = cmd.exe /d /c 'echo native capture'; & { param($text) "$($PSVersionTable.PSVersion.Major)|$text|$captured" } '中文 空格'; Add-Content -LiteralPath '.\runs.txt' -Value ran; cmd.exe /d /c 'exit 37'`,
				Dir:     work, Env: map[string]string{"PATH": path}, Timeout: 30 * time.Second,
			}
			var result sandbox.CommandResult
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
			if result.ExitCode != 37 || strings.TrimSpace(result.Stdout) != version+"|中文 空格|native capture" {
				t.Fatalf("%s command returned %+v, want PowerShell %s output and exit code 37", route, result, version)
			}
			data, err := os.ReadFile(filepath.Join(work, "runs.txt"))
			if err != nil || strings.TrimSpace(string(data)) != "ran" {
				t.Fatalf("side effect = %q, err = %v, want exactly one run", data, err)
			}
		})
	}
}
