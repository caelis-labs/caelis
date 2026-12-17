//go:build darwin || linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
	_ "github.com/caelis-labs/caelis/agent-sdk/sandbox/bwrap"
	_ "github.com/caelis-labs/caelis/agent-sdk/sandbox/seatbelt"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
)

// The system temp directory is normally an ambient write root. Use a separate
// temporary volume on Linux and isolate TMPDIR before the policy is built.
func TestRuntimeApprovedExternalEditsAreScopedToOneCall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	backend := sandbox.BackendSeatbelt
	if runtime.GOOS == "linux" {
		backend = sandbox.BackendBwrap
		var err error
		dir, err = os.MkdirTemp("/dev/shm", "caelis-edit-")
		if err != nil {
			t.Skipf("need a non-scratch temporary directory: %v", err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
		})
	}
	if fsboundary.IsWithinScratchRoots(dir, nil) {
		t.Skip("temporary fixture inside ambient write roots")
	}
	sessions, active := newTestSessionService(t, "external-edit")
	rt, err := New(Config{Sessions: sessions, AgentFactory: chat.Factory{}, Hooks: hook.Set{ToolPolicy: workspacePolicyRegistry(t)}})
	if err != nil {
		t.Fatal(err)
	}
	sb, err := sandbox.New(sandbox.Config{CWD: active.CWD, RequestedBackend: backend, WritableRoots: []string{active.CWD}, SkipAvailabilityProbe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	write, err := filesystem.NewWrite(sb)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := filesystem.NewPatch(sb)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(active.CWD, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "ally-keyboard.desktop")
	sibling := filepath.Join(dir, "other")
	redirected := t.TempDir()
	calls := []model.ToolCall{
		{ID: "create", Name: "Write", Args: `{"path":"link/ally-keyboard.desktop","content":"before"}`},
		{ID: "edit", Name: "Patch", Args: fmt.Sprintf(`{"path":%q,"edits":[{"old":"before","new":"after"}]}`, target)},
		{ID: "retarget", Name: "Write", Args: `{"path":"link/ally-keyboard.desktop","content":"retargeted"}`},
		{ID: "repeat", Name: "Write", Args: fmt.Sprintf(`{"path":%q,"content":"repeat"}`, target)},
		{ID: "sibling", Name: "Write", Args: fmt.Sprintf(`{"path":%q,"content":"sibling"}`, sibling)},
	}
	driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
		if i >= len(calls) {
			return nil
		}
		return calls[i : i+1]
	}}
	var requests []string
	requester := approvalRequesterFunc(func(_ context.Context, req approval.Request) (approval.Response, error) {
		requests = append(requests, req.Tool.Name)
		// Replace the link while review is pending, even though the new
		// destination would otherwise be writable as scratch space.
		if len(requests) == 3 {
			if err := os.Remove(link); err != nil {
				return approval.Response{}, err
			}
			if err := os.Symlink(redirected, link); err != nil {
				return approval.Response{}, err
			}
		}
		if len(requests) <= 3 {
			return approval.Response{Outcome: "selected", OptionID: "allow_once", Approved: true}, nil
		}
		return approval.Response{Outcome: "selected", OptionID: "reject_once"}, nil
	})
	run, err := rt.Run(t.Context(), agent.RunRequest{
		SessionRef: active.SessionRef, Input: "edit",
		AgentSpec:         agent.AgentSpec{Model: driver, Tools: []tool.Tool{write, patch}},
		ApprovalRequester: requester,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drainRunnerEvents(t, run.Handle); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(requests, []string{"Write", "Patch", "Write", "Write", "Write"}) {
		t.Fatalf("approval requests = %v", requests)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "after" {
		t.Fatalf("target = %q, %v", data, err)
	}
	for _, denied := range []string{sibling, filepath.Join(redirected, filepath.Base(target))} {
		if _, err := os.Stat(denied); !os.IsNotExist(err) {
			t.Fatalf("stat %q = %v", denied, err)
		}
	}
	if err := sb.FileSystem().WriteFile(target, []byte("unapproved"), 0o600); !errors.Is(err, sandbox.ErrFilePolicyDenied) {
		t.Fatal("file grant escaped approved call")
	}
}
