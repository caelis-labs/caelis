package runtime

import (
	"context"
	"errors"
	"fmt"
	stdruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
)

// Hold publication until StartCommand has yielded the original handle.
type hostCommandProbe struct {
	sandbox.Runtime
	starts           int
	release, waiting chan struct{}
}

func (p *hostCommandProbe) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	p.starts++
	forward := req.OnOutput
	req.OnOutput = func(chunk sandbox.OutputChunk) {
		<-p.release
		forward(chunk)
	}
	command, err := p.Runtime.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &hostWaitProbe{Session: command, waiting: p.waiting}, nil
}

type hostWaitProbe struct {
	sandbox.Session
	waiting chan struct{}
}

func (s *hostWaitProbe) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout > 0 {
		select {
		case s.waiting <- struct{}{}:
		default:
		}
	}
	return s.Session.Wait(ctx, timeout)
}

func TestHostCommandTaskCancel(t *testing.T) {
	for _, tc := range []struct {
		name, unix, windows string
		want                taskapi.State
		code                int
	}{
		{"running", "exec /bin/sleep 60", "Start-Sleep -Seconds 60", taskapi.StateCancelled, -1},
		{"exited", "exit 0", "exit 0", taskapi.StateCompleted, 0},
		{"nonzero", "exit 7", "exit 7", taskapi.StateFailed, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, active, rt := newRuntimeRunCommandToolTestHarness(t)
			store := newFileTaskStoreForTest(t)
			rt.tasks.store = store
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			native := hostRuntimeForTest(t, dir)
			defer func() { _ = native.Close() }()
			backend := &hostCommandProbe{Runtime: native, release: make(chan struct{}), waiting: make(chan struct{}, 1)}
			command := `printf 'started\n'; ` + tc.unix
			if stdruntime.GOOS == "windows" {
				command = `[Console]::WriteLine('started'); ` + tc.windows
			}
			req := taskapi.CommandStartRequest{Command: command, OperationID: "host-cancel", Workdir: dir}
			started, err := rt.tasks.StartCommand(ctx, active, active.SessionRef, backend, req)
			close(backend.release)
			if err != nil || !started.Running || started.Handle == "" {
				t.Fatalf("start=%+v, %v", started, err)
			}
			producer, err := native.OpenSession(started.Terminal.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			tool := runtimeTaskTool{base: tasktool.New(), sessionRef: active.SessionRef, tasks: rt.tasks}
			var concurrent chan error
			if tc.want == taskapi.StateCancelled {
				observed, err := producer.AwaitOutput(ctx, sandbox.OutputCursor{})
				if err != nil || !observed.Status.Running || observed.Cursor.Stdout == 0 {
					t.Fatalf("before cancellation=%+v, %v", observed, err)
				}
				concurrent = make(chan error, 1)
				go func() {
					snap, err := rt.tasks.Wait(ctx, active.SessionRef, taskapi.ControlRequest{TaskID: started.Ref.TaskID, Principal: session.ActorKindUser, Yield: 20 * time.Second})
					if err == nil && (snap.State != tc.want || snap.Ref != started.Ref || snap.Running || strings.TrimSpace(taskStringValue(snap.Result["result"])) != "started") {
						err = fmt.Errorf("concurrent wait lost the original cancelled result: %+v", snap)
					}
					concurrent <- err
				}()
				select {
				case <-backend.waiting:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			} else {
				status, err := producer.Wait(ctx, 20*time.Second)
				if err != nil || status.Running || status.ExitCode != tc.code {
					t.Fatalf("exit=%+v, %v", status, err)
				}
				entry, err := store.Get(ctx, started.Ref.TaskID)
				if err != nil || !entry.Running {
					t.Fatalf("expected uncollected Task: %+v, %v", entry, err)
				}
			}
			for i, action := range []string{"cancel", "wait", "cancel", "wait"} {
				args := map[string]any{"action": action, "handle": started.Handle}
				if action == "wait" {
					args["yield_time_ms"] = 5000
					if i == 3 {
						args["yield_time_ms"] = 0
					}
				}
				result := testToolResultPayload(t, callRuntimeTaskTool(t, tool, args))
				t.Logf("Task.%s = %v", action, result)
				if result["handle"] != started.Handle || result["state"] != string(tc.want) {
					t.Fatalf("Task.%s = %#v, want %s", action, result, tc.want)
				}
				if action == "wait" {
					code, ok := taskInt64Value(result["exit_code"])
					if strings.TrimSpace(taskStringValue(result["result"])) != "started" || ok != (tc.code >= 0) || ok && code != int64(tc.code) {
						t.Fatalf("Task.wait = %#v", result)
					}
				}
				if concurrent != nil {
					if err := <-concurrent; err != nil {
						t.Fatal(err)
					}
					concurrent = nil
				}
			}
			again, err := rt.tasks.StartCommand(ctx, active, active.SessionRef, backend, req)
			rt.tasks.mu.RLock()
			live := rt.tasks.tasks[started.Ref.TaskID] != nil
			rt.tasks.mu.RUnlock()
			if live {
				t.Fatal("settled command retained in live registry")
			}
			if err != nil || again.Ref != started.Ref || again.State != tc.want || backend.starts != 1 {
				t.Fatalf("same operation = %+v, %v, starts=%d", again, err, backend.starts)
			}
		})
	}
}

type unknownHostExit struct{ *commandTerminateProbeSession }

func (s unknownHostExit) Status(ctx context.Context) (sandbox.SessionStatus, error) {
	status, err := s.commandTerminateProbeSession.Status(ctx)
	if !status.Running {
		status.Outcome = sandbox.SessionOutcomeUnknown
	}
	return status, err
}

func (s unknownHostExit) Wait(ctx context.Context, _ time.Duration) (sandbox.SessionStatus, error) {
	return s.Status(ctx)
}

func TestHostCommandTaskUnknownExitWithOutput(t *testing.T) {
	_, active, rt := newRuntimeRunCommandToolTestHarness(t)
	rt.tasks.store = newFileTaskStoreForTest(t)
	running := true
	const reason = "host wait: exit code unavailable"
	handle := unknownHostExit{&commandTerminateProbeSession{
		yieldProbeSandboxSession: &yieldProbeSandboxSession{
			statusRunning: &running,
			result:        sandbox.CommandResult{Backend: sandbox.BackendHost, Stdout: "started", ExitCode: -1},
			resultErr:     errors.New(reason),
		},
	}}
	backend := newCommandStartProbe(handle, nil)
	req := taskapi.CommandStartRequest{Command: "fixture", OperationID: "missing-exit"}
	started, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
	if err != nil {
		t.Fatal(err)
	}
	tool := runtimeTaskTool{base: tasktool.New(), sessionRef: active.SessionRef, tasks: rt.tasks}
	for _, yield := range []int{0, 5000} {
		cancelled := testToolResultPayload(t, callRuntimeTaskTool(t, tool, map[string]any{"action": "cancel", "handle": started.Handle}))
		if cancelled["state"] != string(taskapi.StateUnknownOutcome) {
			t.Fatalf("Task.cancel = %#v", cancelled)
		}
		waited := testToolResultPayload(t, callRuntimeTaskTool(t, tool, map[string]any{"action": "wait", "handle": started.Handle, "yield_time_ms": yield}))
		if waited["state"] != string(taskapi.StateUnknownOutcome) || waited["result"] != "started" || waited["error"] != reason || waited["exit_code"] != nil {
			t.Errorf("Task.wait = %#v", waited)
		}
	}
	again, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
	if err != nil || again.Ref != started.Ref || again.State != taskapi.StateUnknownOutcome || backend.startCalls() != 1 || handle.terminateCalls() != 1 {
		t.Fatalf("same operation = %+v, %v starts=%d cancels=%d", again, err, backend.startCalls(), handle.terminateCalls())
	}
}

// Both waits enter the producer before the output gate opens. Neither
// has a canonical tool result to recover when its peer removes the live Task.
func TestHostCommandTaskParallelWait(t *testing.T) {
	_, active, rt := newRuntimeRunCommandToolTestHarness(t)
	rt.tasks.store = newFileTaskStoreForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	native := hostRuntimeForTest(t, dir)
	defer func() { _ = native.Close() }()
	backend := &hostCommandProbe{Runtime: native, release: make(chan struct{}), waiting: make(chan struct{}, 2)}
	release := sync.OnceFunc(func() { close(backend.release) })
	defer release()
	command := `printf 'marker\ntail\n'; exit 7`
	if stdruntime.GOOS == "windows" {
		command = `[Console]::WriteLine('marker'); [Console]::WriteLine('tail'); exit 7`
	}
	req := taskapi.CommandStartRequest{Command: command, OperationID: "parallel-wait", Workdir: dir}
	started, err := rt.tasks.StartCommand(ctx, active, active.SessionRef, backend, req)
	if err != nil || !started.Running {
		t.Fatalf("start=%+v, %v", started, err)
	}
	wait := taskapi.ControlRequest{TaskID: started.Ref.TaskID, Principal: session.ActorKindUser, Yield: 20 * time.Second}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			got, err := rt.tasks.Wait(ctx, active.SessionRef, wait)
			code, ok := taskInt64Value(got.Result["exit_code"])
			output := strings.ReplaceAll(taskStringValue(got.Result["result"]), "\r\n", "\n")
			if err == nil && (got.Ref != started.Ref || got.State != taskapi.StateFailed || !ok || code != 7 || output != "marker\ntail" || got.Result["latest_output"] != nil) {
				err = fmt.Errorf("incomplete terminal receipt: %+v", got)
			}
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-backend.waiting:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	release()
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if backend.starts != 1 {
		t.Fatalf("starts = %d", backend.starts)
	}
}
