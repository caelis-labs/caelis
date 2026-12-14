//go:build windows

package mxc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"
)

const renameProbeSelector = "-test.run=^TestGoRenameProbe$"
const renameProbePassed = "--- PASS: TestGoRenameProbe "

func renameProbeCommand(exe string) string {
	// PowerShell splits an unquoted -test.v into -test and .v.
	return "& '" + strings.ReplaceAll(exe, "'", "''") + "' '" + renameProbeSelector + "' '-test.v'; exit $LASTEXITCODE"
}

// Exercise PowerShell argument parsing even when the sandbox E2E is disabled.
func TestRenameProbePowerShell(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := winps.CommandContext(t.Context(), renameProbeCommand(exe), winps.Options{})
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), renameProbePassed) {
		t.Fatalf("PowerShell probe: %v\n%s", err, out)
	}
}

// Run the same Go executable in each cell. The platform job uses restricted
// tokens. A supported MXC host can request ProcessContainer without fallback.
func TestWindowsWorkspaceRename(t *testing.T) {
	backend := sandbox.BackendWindows
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") == "1" {
		backend = sandbox.BackendWindowsMXC
	} else if os.Getenv("CAELIS_WINDOWS_SANDBOX_E2E") != "1" {
		t.Skip("requires native Windows sandbox execution")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce Git's directory and linked-worktree pointer layouts without
	// exposing the checkout or its real metadata to either process.
	root := t.TempDir()
	repo, linked := filepath.Join(root, "repo"), filepath.Join(root, "linked")
	admin := filepath.Join(repo, ".git", "worktrees", "linked")
	for _, dir := range []string{admin, filepath.Join(repo, "tmp"), filepath.Join(linked, "tmp")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: ../repo/.git/worktrees/linked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, work := range []string{repo, linked} {
		temp := filepath.Join(work, "tmp")
		t.Run(filepath.Base(work)+"/host", func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, renameProbeSelector, "-test.v")
			cmd.Dir = work
			cmd.Env = append(cmd.Environ(), "TMP="+temp, "TEMP="+temp)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), renameProbePassed) {
				t.Fatalf("host probe: %v\n%s", err, out)
			}
		})
		t.Run(filepath.Base(work)+"/"+string(backend), func(t *testing.T) {
			rt, err := sandbox.New(sandbox.Config{
				CWD: work, StateDir: t.TempDir(), HostAuthorityDir: t.TempDir(),
				WritableRoots: []string{work}, RequestedBackend: backend,
			})
			if err != nil {
				t.Fatalf("initialize %s: %v", backend, err)
			}
			defer func() {
				if err := rt.Close(); err != nil {
					t.Error(err)
				}
			}()
			result, err := rt.Run(t.Context(), sandbox.CommandRequest{
				Command:     renameProbeCommand(exe),
				Env:         map[string]string{"TMP": temp, "TEMP": temp},
				Timeout:     45 * time.Second,
				Constraints: sandbox.Constraints{Route: sandbox.RouteSandbox, Backend: backend, Permission: sandbox.PermissionWorkspaceWrite},
			})
			t.Logf("route=%s backend=%s exit=%d", result.Route, result.Backend, result.ExitCode)
			if err != nil || result.Route != sandbox.RouteSandbox || result.Backend != backend || result.ExitCode != 0 || !strings.Contains(result.Stdout, renameProbePassed) {
				t.Fatalf("probe route=%s backend=%s exit=%d: %v\n%s\n%s", result.Route, result.Backend, result.ExitCode, err, result.Stdout, result.Stderr)
			}
		})
	}
}

// Compare the two APIs on independent staged files. A successful path-based
// rename cannot erase a failed handle-relative rename.
func TestGoRenameProbe(t *testing.T) {
	for _, method := range []string{"Root.Rename", "Rename"} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal("open root:", err)
			}
			defer func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			}()
			for _, body := range []string{"initial", "replacement"} {
				if err := root.WriteFile("staged", []byte(body), 0o600); err != nil {
					t.Fatalf("%s stage: %v", body, err)
				}
				if method == "Root.Rename" {
					err = root.Rename("staged", "published")
				} else {
					err = os.Rename(filepath.Join(dir, "staged"), filepath.Join(dir, "published"))
				}
				if err != nil {
					t.Fatalf("%s publish: %v", body, err)
				}
				if data, err := root.ReadFile("published"); err != nil || string(data) != body {
					t.Fatalf("%s readback: %q, %v", body, data, err)
				}
			}
		})
	}
}
