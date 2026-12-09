//go:build windows

package runtime

import (
	"os"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/mxc"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
)

func runRuntimeSandboxTestHelper(args []string) (int, bool) { return mxc.RunHelper(args) }

func TestRuntimeCommandTTYDefaultTaskWriteSubmitsWindowsLine(t *testing.T) {
	t.Parallel()
	assertWindowsTaskWrite(t, func(cwd string) sandbox.Runtime { return hostRuntimeForTest(t, cwd) })
}

func TestRuntimeWindowsSandboxTaskWrite(t *testing.T) {
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") != "1" {
		t.Skip("requires native Windows MXC and restricted-token execution")
	}
	for _, backend := range []struct {
		name sandbox.Backend
		open func(sandbox.Config) (sandbox.Runtime, error)
	}{
		{sandbox.BackendWindows, windows.New},
		{sandbox.BackendWindowsMXC, mxc.New},
	} {
		t.Run(string(backend.name), func(t *testing.T) {
			assertWindowsTaskWrite(t, func(cwd string) sandbox.Runtime {
				rt, err := backend.open(sandbox.Config{
					CWD: cwd, WritableRoots: []string{cwd}, StateDir: t.TempDir(), HostAuthorityDir: t.TempDir(),
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rt.Close() })
				return rt
			})
		})
	}
}

func assertWindowsTaskWrite(t *testing.T, open func(string) sandbox.Runtime) {
	t.Helper()
	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	executor := open(activeSession.CWD)

	runResult := callRuntimeRunCommandTool(t, runtimeCommandTool{
		base:       mustRuntimeRunCommandTool(t, executor),
		session:    session.CloneSession(activeSession),
		sessionRef: activeSession.SessionRef,
		tasks:      runtime.tasks,
	}, map[string]any{
		"command":       "$value = [Console]::ReadLine(); [Console]::Write(\"got:$value\")",
		"workdir":       activeSession.CWD,
		"yield_time_ms": 0,
		"tty":           true,
	})
	running := testToolResultPayload(t, runResult)
	if running["state"] != "in_progress" || running["supports_input"] != true {
		t.Fatalf("RunCommand payload = %#v, want running input-capable task", running)
	}
	handle, _ := running["handle"].(string)
	taskTool := runtimeTaskTool{
		base:       tasktool.New(),
		sessionRef: activeSession.SessionRef,
		tasks:      runtime.tasks,
	}
	partial := callRuntimeTaskTool(t, taskTool, map[string]any{
		"action": "write", "handle": handle, "input": "de", "append_newline": false,
	})
	if got := testToolResultPayload(t, partial); got["state"] != "in_progress" {
		t.Fatalf("exact bytes unexpectedly completed a line: %#v", got)
	}
	writeResult := callRuntimeTaskTool(t, taskTool, map[string]any{
		"action": "write",
		"handle": handle,
		"input":  "mo",
	})
	completed := testToolResultPayload(t, writeResult)
	if completed["state"] == "in_progress" {
		waitResult := callRuntimeTaskTool(t, taskTool, map[string]any{
			"action": "wait",
			"handle": handle,
		})
		completed = testToolResultPayload(t, waitResult)
	}
	if completed["state"] != string(taskapi.StateCompleted) {
		t.Fatalf("Task write payload = %#v, want completed", completed)
	}
	if got, _ := completed["result"].(string); !strings.Contains(got, "got:demo") {
		t.Fatalf("Task write result = %q, want Windows line submission", got)
	}
}
