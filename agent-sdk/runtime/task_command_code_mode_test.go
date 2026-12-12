package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
)

type commandTerminalFaultStore struct {
	*sessionfile.TaskStore
	state  taskapi.State
	failed atomic.Bool
}

func (s *commandTerminalFaultStore) Put(ctx context.Context, req taskapi.PutRequest) (*taskapi.Entry, error) {
	if req.Entry.Kind == taskapi.KindCommand && req.Entry.State == s.state && s.failed.CompareAndSwap(false, true) {
		// A storage error can share the code of a recoverable input error.
		return nil, tool.NewError(tool.ErrorCodeInvalidInput, "private storage failure")
	}
	return s.TaskStore.Put(ctx, req)
}

type commandLostStatusRuntime struct{ sandbox.Runtime }
type commandLostStatusSession struct{ sandbox.Session }

func (r commandLostStatusRuntime) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	s, err := r.Runtime.Start(ctx, req)
	if err != nil {
		return s, err
	}
	return commandLostStatusSession{s}, nil
}

func (s commandLostStatusSession) Wait(ctx context.Context, yield time.Duration) (sandbox.SessionStatus, error) {
	if _, err := s.Session.Wait(ctx, yield); err != nil {
		return sandbox.SessionStatus{}, err
	}
	return sandbox.SessionStatus{}, errors.New("command wait unavailable")
}

func (commandLostStatusSession) Status(context.Context) (sandbox.SessionStatus, error) {
	return sandbox.SessionStatus{}, errors.New("command status unavailable")
}

func TestCodeModeRunCommandSettlement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		command, script taskapi.State
		effect          session.ToolOutcome
	}{
		{"terminal_put", taskapi.StateRunning, taskapi.StateFailed, session.ToolOutcomeSucceeded},
		{"lost_status", taskapi.StateUnknownOutcome, taskapi.StateUnknownOutcome, session.ToolOutcomeUnknown},
		{"lost_status_and_put", taskapi.StateRunning, taskapi.StateUnknownOutcome, session.ToolOutcomeUnknown},
		{"start_rejected", taskapi.StateFailed, taskapi.StateCompleted, session.ToolOutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, active, root := codeModeStore(t)
			native := hostRuntimeForTest(t, root)
			defer native.Close()
			backend := &codeModeCommandSandbox{Runtime: native}
			files := sessionfile.NewTaskStore(store)
			var tasks taskapi.Store = files
			switch tc.name {
			case "terminal_put":
				tasks = &commandTerminalFaultStore{TaskStore: files, state: taskapi.StateCompleted}
			case "lost_status", "lost_status_and_put":
				backend.Runtime = commandLostStatusRuntime{native}
				if tc.name == "lost_status_and_put" {
					tasks = &commandTerminalFaultStore{TaskStore: files, state: taskapi.StateUnknownOutcome}
				}
			case "start_rejected":
				backend.startErr = errors.New("command start rejected")
			}
			var continued atomic.Bool
			after := tool.NamedTool{Def: tool.Definition{Name: "AfterCommand", InputSchema: map[string]any{"type": "object"}}, Invoke: func(context.Context, tool.Call) (tool.Result, error) {
				continued.Store(true)
				return tool.Result{}, nil
			}}
			target := filepath.Join(root, "effect.txt")
			code := `const reply = await RunCommand({command:` + stringJSONForCommandTest(shellWriteFileForTest(target, "once")) + `});
await AfterCommand({});
return {recovered:reply.ok === false && reply.outcome === "failed"};`
			driver := &mcpScriptModel{steps: func(i int, _ *model.Request) []model.ToolCall {
				if i == 0 {
					return []model.ToolCall{{ID: "script", Name: codemode.ToolName, Args: string(mustJSONRaw(map[string]any{"code": code}))}}
				}
				return nil
			}}
			rt, err := New(Config{Sessions: store, TaskStore: tasks, AgentFactory: chat.Factory{}, Hooks: hook.Set{ToolPolicy: mcpFixturePolicy()}, DefaultPolicyMode: "mcp-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rt.ReleaseCodeModeEnvironments() }()
			spec := agent.AgentSpec{Model: driver, Tools: []tool.Tool{mustRuntimeRunCommandTool(t, backend), after, &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}, Sandbox: native}}}
			run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: "run a command", AgentSpec: spec})
			if err != nil {
				t.Fatal(err)
			}
			defer run.Handle.Close()
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
			if backend.starts.Load() != 1 || len(driver.requests) != 2 {
				t.Fatalf("command starts=%d, model requests=%d", backend.starts.Load(), len(driver.requests))
			}
			if data, err := os.ReadFile(target); backend.startErr == nil && (err != nil || string(data) != "once") {
				t.Fatalf("command effect=%q, %v", data, err)
			}
			visible := errorDeliveryModelResult(t, driver.requests[1], "script")
			raw := errorDeliveryJSON(t, visible.Content)
			recovered := tc.script == taskapi.StateCompleted
			if visible.IsError == recovered || continued.Load() != recovered || bytes.Contains(raw, []byte("private storage failure")) {
				t.Errorf("script continued=%v, error=%v, reply=%s", continued.Load(), visible.IsError, raw)
			}
			reopened := newLogicalFileStore(t, sessionfile.Config{RootDir: filepath.Join(root, "sessions")})
			entries, err := sessionfile.NewTaskStore(reopened).ListSession(t.Context(), active.SessionRef)
			if err != nil || len(entries) != 2 {
				t.Fatalf("Tasks=%+v, %v", entries, err)
			}
			var callID, handle string
			for _, e := range entries {
				if e.Kind == taskapi.KindCommand {
					callID, handle = taskStringValue(e.Metadata["parent_call"]), e.Handle
					if e.State != tc.command || e.Running != (tc.command == taskapi.StateRunning) {
						t.Errorf("command Task=%+v", e)
					}
				} else if e.Kind != taskapi.KindCodeMode || e.State != tc.script || e.Running {
					t.Errorf("script Task=%+v", e)
				}
			}
			events, err := reopened.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef, IncludeTransient: true})
			if err != nil {
				t.Fatal(err)
			}
			var child *session.EventTool
			for _, e := range events {
				if e.Type == session.EventTypeToolResult && e.Tool != nil && e.Tool.Name == shell.RunCommandToolName {
					child = e.Tool
				}
			}
			if child == nil || child.ID != callID || child.Outcome != tc.effect || child.Result == nil {
				t.Fatalf("command receipt=%+v, want %s on %s", child, tc.effect, callID)
			}
			payload := testToolResultPayload(t, child.Result)
			if handle == "" || payload["handle"] != handle || tc.effect == session.ToolOutcomeSucceeded && payload["exit_code"] != float64(0) {
				t.Fatalf("command Task %s lost its result: %+v", handle, payload)
			}
			if recovered {
				if !bytes.Contains(raw, []byte(`"recovered":true`)) {
					t.Fatalf("start rejection not delivered as a tool failure: %s", raw)
				}
			} else {
				failure := errorDeliveryFailure(t, visible.Content)
				if failure.CallID != callID || failure.Outcome != string(tc.effect) || failure.Tool != shell.RunCommandToolName {
					t.Fatalf("lost command disposition: %+v", failure)
				}
				wantCode := errorcode.Internal
				if tc.effect == session.ToolOutcomeUnknown {
					wantCode = errorcode.UnknownOutcome
					if !bytes.Contains(raw, []byte("Do not replay")) {
						t.Fatalf("missing replay warning: %s", raw)
					}
				}
				if code := errorDeliveryErrorCode(t, visible.Content); code != string(wantCode) {
					t.Fatalf("expected %s, got %s: %s", wantCode, code, raw)
				}
			}
			messages, err := chat.ProjectMessages(t.Context(), active, events)
			if err != nil {
				t.Fatal(err)
			}
			if replay := errorDeliveryModelResult(t, &model.Request{Messages: messages}, "script"); !reflect.DeepEqual(visible, replay) {
				t.Fatalf("replay=%+v, live=%+v", replay, visible)
			}
		})
	}
}
