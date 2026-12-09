//go:build windows

package gatewayapp_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func TestApplicationNativeWindowsWorkspaceSelection(t *testing.T) {
	if os.Getenv("CAELIS_TEST_APPLICATION_NATIVE") != "1" {
		t.Skip("requires native Windows sandbox execution")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	store, notebook, defaultWorkspace := filepath.Join(root, "store"), filepath.Join(root, "Notebook"), filepath.Join(root, "default")
	storeWorkspace := filepath.Join(store, "store-workspace")
	for _, dir := range []string{notebook, defaultWorkspace, storeWorkspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("ambient"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := &nativeModelScript{}
	host := startApplicationHTTPHost(t, store, defaultWorkspace, model)
	defer host.close(t)
	client, notebookID := nativeHostSession(t, ctx, host, notebook)
	profile := sessionprofile.Profile{Version: "native/1", Model: "custom/gpt-4.1", ToolsVersion: "native/1", Execution: "workspace-write"}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-without-cwd"}, Profile: &profile,
	})
	if err != nil || created.SessionID == "" {
		t.Fatalf("create profile without cwd: %+v, %v", created, err)
	}
	profile.Workspace.CWD = storeWorkspace
	insideStore, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-inside-store"}, Profile: &profile,
	})
	if err != nil || insideStore.SessionID == "" {
		t.Fatalf("create profile inside Store: %+v, %v", insideStore, err)
	}
	tasks := file.NewTaskStore(file.NewStore(file.Config{RootDir: filepath.Join(store, "sessions")}))
	var notebookBackend sandbox.Backend
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") == "1" {
		notebookBackend = sandbox.BackendWindowsMXC
	}
	for _, tc := range []struct {
		name, id, cwd string
		backend       sandbox.Backend
	}{
		{"default workspace", created.SessionID, defaultWorkspace, notebookBackend},
		{"Store workspace", insideStore.SessionID, storeWorkspace, sandbox.BackendWindows},
		{"Notebook workspace", notebookID, notebook, notebookBackend},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Backend selection is independent in each workspace; an earlier
			// case must not consume the later case's execution budget.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			commandBackend := func(count int, want sandbox.Backend) sandbox.Backend {
				t.Helper()
				entries, err := tasks.ListSession(ctx, session.SessionRef{SessionID: tc.id})
				if err != nil || len(entries) != count {
					t.Fatalf("persisted command Tasks = %d, %v, want %d", len(entries), err, count)
				}
				for _, entry := range entries {
					got := entry.Terminal.Backend
					if got != sandbox.BackendWindows && got != sandbox.BackendWindowsMXC || want != "" && got != want {
						t.Fatalf("command Task %s used backend %q, want %q", entry.TaskID, got, want)
					}
				}
				return entries[0].Terminal.Backend
			}
			// Ambient read access is shared by both Windows backends.
			command := "$ErrorActionPreference='Stop'; try { $access = [IO.File]::ReadAllText(" + psQuote(outside) +
				") } catch { $access = 'contained' }; Add-Content -LiteralPath 'first.txt' -Value \"once|$access\" -NoNewline"
			model.set(nativeCommandTool(t, command))
			nativePrompt(t, ctx, client, tc.id, "first-"+tc.id)
			backend := commandBackend(1, tc.backend)
			const want = "once|ambient"
			if data, err := os.ReadFile(filepath.Join(tc.cwd, "first.txt")); err != nil || string(data) != want {
				t.Fatalf("first command on %s wrote %q, %v, want %q", backend, data, err, want)
			}
			if tc.name != "default workspace" || backend != sandbox.BackendWindowsMXC {
				return
			}

			// Add an ordinary workspace junction under a protected directory
			// after activation. Alias enumeration cannot cover it, but existing
			// sandbox routing and unrelated permitted effects must not change.
			git := filepath.Join(tc.cwd, ".git")
			target := filepath.Join(tc.cwd, "fixture-target")
			for _, dir := range []string{git, target} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			junction := filepath.Join(git, "fixture-junction")
			proc := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "mklink", "/j", junction, target)
			if output, err := proc.CombinedOutput(); err != nil {
				t.Fatalf("create fixture junction: %v: %s", err, output)
			}
			model.set(nativeModelTool{"Write", `{"path":"file-tool.txt","content":"file tool worked"}`},
				nativeCommandTool(t, command))
			nativePrompt(t, ctx, client, tc.id, "after-workspace-change")
			commandBackend(2, backend)
			if data, err := os.ReadFile(filepath.Join(tc.cwd, "first.txt")); err != nil || string(data) != want+want {
				t.Fatalf("post-activation command changed backend or repeated effect: %q, %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(tc.cwd, "file-tool.txt")); err != nil || string(data) != "file tool worked" {
				t.Fatalf("post-activation file operation = %q, %v", data, err)
			}
		})
	}
}
