//go:build windows

package runtime

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/mxc"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
)

func runRuntimeSandboxTestHelper(args []string) (int, bool) {
	if len(args) == 4 && args[0] == "--internal-mxc" && args[1] == "run" {
		state := filepath.Dir(filepath.Dir(args[3]))
		fault, _ := os.ReadFile(filepath.Join(state, "task-launch-fault"))
		switch string(fault) {
		case "start failure":
			// Readiness ran with the real request. Have the native spawn API
			// reject this launch before it can start the user's command.
			const request = `{"version":"1.0.0","containment":"processcontainer","process":{"commandLine":""}}`
			if os.Setenv("CAELIS_MXC_REQUEST_COUNT", "1") != nil ||
				os.Setenv("CAELIS_MXC_REQUEST_0", base64.StdEncoding.EncodeToString([]byte(request))) != nil {
				return 2, true
			}
		case "lost receipt":
			code, handled := mxc.RunHelper(args)
			if code == 0 && os.Remove(args[3]) != nil {
				return 2, true
			}
			return code, handled
		}
	}
	return mxc.RunHelper(args)
}

func TestRuntimeMXCTaskDistinguishesLaunchOutcomes(t *testing.T) {
	if os.Getenv("CAELIS_TEST_MXC_NATIVE") != "1" {
		t.Skip("requires native Windows MXC")
	}
	for _, tc := range []struct {
		name    string
		outcome taskapi.State
	}{
		{"start failure", taskapi.StateFailed},
		{"lost receipt", taskapi.StateUnknownOutcome},
		{"cancelled", taskapi.StateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, active, rt := newRuntimeRunCommandToolTestHarness(t)
			rt.tasks.store = newSagaTaskStore()
			state := t.TempDir()
			backend, err := mxc.New(sandbox.Config{
				CWD: active.CWD, WritableRoots: []string{active.CWD}, StateDir: state,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = backend.Close() })
			if tc.outcome != taskapi.StateCancelled {
				if err := os.WriteFile(filepath.Join(state, "task-launch-fault"), []byte(tc.name), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := `$ErrorActionPreference='Stop'; Add-Content -NoNewline -LiteralPath 'once.txt' -Value 'once'`
			if tc.outcome == taskapi.StateCancelled {
				command += `; Start-Sleep -Seconds 60`
			}
			req := taskapi.CommandStartRequest{Command: command, OperationID: "native-task-outcome", Workdir: active.CWD}
			started, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if err != nil || started.Handle == "" {
				t.Fatalf("start = %+v, %v", started, err)
			}
			taskTool := runtimeTaskTool{base: tasktool.New(), sessionRef: active.SessionRef, tasks: rt.tasks}
			effect := filepath.Join(active.CWD, "once.txt")
			if tc.outcome == taskapi.StateCancelled {
				deadline := time.Now().Add(6 * time.Second)
				for {
					if data, err := os.ReadFile(effect); err == nil && string(data) == "once" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("command did not start before cancellation")
					}
					time.Sleep(20 * time.Millisecond)
				}
				callRuntimeTaskTool(t, taskTool, map[string]any{"action": "cancel", "handle": started.Handle})
			}
			waited := callRuntimeTaskTool(t, taskTool, map[string]any{"action": "wait", "handle": started.Handle, "yield_time_ms": 6000})
			if payload := testToolResultPayload(t, waited); payload["state"] != string(tc.outcome) {
				t.Fatalf("Task.wait = %#v, want %s", payload, tc.outcome)
			}
			again, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if err != nil || again.Ref != started.Ref || again.State != tc.outcome || again.Running {
				t.Fatalf("same submission returned %+v, %v", again, err)
			}
			if _, ok := again.Result["exit_code"]; ok {
				t.Fatalf("unavailable command exit code was reported: %#v", again.Result)
			}
			data, err := os.ReadFile(effect)
			if tc.outcome == taskapi.StateFailed {
				if !os.IsNotExist(err) {
					t.Fatalf("failed launch produced an effect: %q, %v", data, err)
				}
				producer, err := backend.OpenSession(started.Terminal.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := producer.Result(t.Context()); err == nil || !strings.Contains(err.Error(), "MXC could not start ProcessContainer") {
					t.Fatalf("expected native startup rejection, got %v", err)
				}
			} else if err != nil || string(data) != "once" {
				t.Fatalf("execution effect = %q, %v, want exactly one", data, err)
			}
		})
	}
}
