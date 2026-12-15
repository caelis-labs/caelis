//go:build windows

package mxc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"
	"golang.org/x/sys/windows"
)

const renameProbeSelector = "-test.run=^TestGoRenameProbe$"
const renameProbePassed = "--- PASS: TestGoRenameProbe "
const renameWorkspaceEnv = "CAELIS_TEST_RENAME_WORKSPACE"

func workspaceProbePassed(output string) bool {
	return strings.Contains(output, renameProbePassed) && strings.Contains(output, "--- PASS: TestGoRenameProbe/workspace ")
}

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
			cmd.Env = append(cmd.Environ(), "TMP="+temp, "TEMP="+temp, renameWorkspaceEnv+"="+temp)
			out, err := cmd.CombinedOutput()
			if err != nil || !workspaceProbePassed(string(out)) {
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
			status := sandbox.SelectionStatus(rt)
			if status.ResolvedBackend != backend || status.FallbackToHost || status.FallbackReason != "" {
				t.Fatalf("unexpected selection for %s: %+v", backend, status)
			}
			result, err := rt.Run(t.Context(), sandbox.CommandRequest{
				Command:     renameProbeCommand(exe),
				Env:         map[string]string{"TMP": temp, "TEMP": temp, renameWorkspaceEnv: temp},
				Timeout:     45 * time.Second,
				Constraints: sandbox.Constraints{Route: sandbox.RouteSandbox, Backend: backend, Permission: sandbox.PermissionWorkspaceWrite},
			})
			t.Logf("resolved=%s route=%s backend=%s exit=%d", status.ResolvedBackend, result.Route, result.Backend, result.ExitCode)
			if err != nil || result.Route != sandbox.RouteSandbox || result.Backend != backend || result.ExitCode != 0 || !workspaceProbePassed(result.Stdout) {
				t.Fatalf("probe route=%s backend=%s exit=%d: %v\n%s\n%s", result.Route, result.Backend, result.ExitCode, err, result.Stdout, result.Stderr)
			}
		})
	}
}

// Compare the two APIs on independent staged files. A successful path-based
// rename cannot erase a failed handle-relative rename.
func TestGoRenameProbe(t *testing.T) {
	probeRenames(t, t.TempDir())
	// ProcessContainer can redirect TEMP and TMP. Also exercise the exact
	// directory shared with the Host, independently of the process temp path.
	if work := os.Getenv(renameWorkspaceEnv); work != "" {
		t.Run("workspace", func(t *testing.T) {
			probeRenames(t, work)
		})
	}
}

func probeRenames(t *testing.T, parent string) {
	for _, method := range []string{"Root.Rename", "Rename"} {
		t.Run(method, func(t *testing.T) {
			dir, err := os.MkdirTemp(parent, "rename-")
			if err != nil {
				t.Fatal("create probe directory:", err)
			}
			defer func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			}()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal("open root:", err)
			}
			defer func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			}()
			t.Run("publish", func(t *testing.T) {
				probePublish(t, root, method, "published", "", "initial")
				probePublish(t, root, method, "published", "initial", "replacement")
			})
			// Exercise replacement even if the first publish failed.
			t.Run("existing", func(t *testing.T) {
				if err := root.WriteFile("existing", []byte("original"), 0o600); err != nil {
					t.Fatal("seed target:", err)
				}
				probePublish(t, root, method, "existing", "original", "replacement")
			})
		})
	}
}

func probePublish(t *testing.T, root *os.Root, method, target, prior, body string) {
	t.Helper()
	staged := target + ".tmp"
	if err := root.WriteFile(staged, []byte(body), 0o600); err != nil {
		t.Fatalf("%s stage: %v", body, err)
	}
	var err error
	if method == "Root.Rename" {
		err = root.Rename(staged, target)
	} else {
		err = os.Rename(filepath.Join(root.Name(), staged), filepath.Join(root.Name(), target))
	}
	if err != nil {
		switch {
		case errors.Is(err, windows.ERROR_INVALID_HANDLE):
			t.Log("ERROR_INVALID_HANDLE (6) during publication")
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			t.Log("ERROR_ACCESS_DENIED (5) during publication")
		}
		if data, readErr := root.ReadFile(staged); readErr != nil || string(data) != body {
			t.Errorf("staged file changed after failed publish: %q, %v", data, readErr)
		}
		data, readErr := root.ReadFile(target)
		if prior == "" {
			if !errors.Is(readErr, os.ErrNotExist) {
				t.Errorf("expected absent target after failed publish, got %q, %v", data, readErr)
			}
		} else if readErr != nil || string(data) != prior {
			t.Errorf("target changed after failed publish: %q, %v", data, readErr)
		}
		t.Fatalf("%s publish: %v", body, err)
	}
	if data, err := root.ReadFile(target); err != nil || string(data) != body {
		t.Fatalf("%s readback: %q, %v", body, data, err)
	}
	if _, err := root.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s staged file after publish: %v", body, err)
	}
}
