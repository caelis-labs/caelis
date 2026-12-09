//go:build windows

package gatewayapp_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	store, notebook := filepath.Join(root, "store"), filepath.Join(root, "Notebook")
	if err := os.Mkdir(notebook, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("ambient"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := &nativeModelScript{}
	host := startApplicationHTTPHost(t, store, notebook, model)
	defer host.close(t)
	client, notebookID := nativeHostSession(t, ctx, host, notebook)
	profile := sessionprofile.Profile{Version: "native/1", Model: "custom/gpt-4.1", ToolsVersion: "native/1", Execution: "workspace-write"}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-without-cwd"}, Profile: &profile,
	})
	if err != nil || created.SessionID == "" {
		t.Fatalf("create profile without cwd: %+v, %v", created, err)
	}
	notebookBackend := "windows"
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") == "1" {
		notebookBackend = "windows-mxc"
	}
	for _, tc := range []struct{ name, id, cwd, backend string }{
		{"Store workspace", created.SessionID, filepath.Join(store, "applications", created.SessionID), "windows"},
		{"Notebook workspace", notebookID, notebook, notebookBackend},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use the actual command's read boundary to distinguish the backends.
			command := "$ErrorActionPreference='Stop'; try { $access = [IO.File]::ReadAllText(" + psQuote(outside) +
				") } catch { $access = 'contained' }; Add-Content -LiteralPath 'first.txt' -Value \"once|$access\" -NoNewline"
			model.set(nativeCommandTool(t, command))
			nativePrompt(t, ctx, client, tc.id, "first-"+tc.id)
			want := "once|ambient"
			if tc.backend == "windows-mxc" {
				want = "once|contained"
			}
			if data, err := os.ReadFile(filepath.Join(tc.cwd, "first.txt")); err != nil || string(data) != want {
				t.Fatalf("first command on %s wrote %q, %v, want %q", tc.backend, data, err, want)
			}
		})
	}
}
