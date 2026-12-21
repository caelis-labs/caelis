package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
)

type failFromPutTaskStore struct {
	*sagaTaskStore
	mu       sync.Mutex
	puts     int
	failFrom int
	err      error
}

type fenceContendedBackfillTaskStore struct {
	taskapi.Store
	mu            sync.Mutex
	authoritative *taskapi.Entry
	contended     bool
	putCalls      int
}

type commandTerminalGateTaskStore struct {
	*sagaTaskStore
	started chan struct{}
	release chan struct{}
	err     error
	once    sync.Once
}

type commandIntentGateTaskStore struct {
	*sagaTaskStore
	committed chan struct{}
	release   chan struct{}
	once      sync.Once
}

func newCommandIntentGateTaskStore() *commandIntentGateTaskStore {
	return &commandIntentGateTaskStore{
		sagaTaskStore: newSagaTaskStore(),
		committed:     make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (s *commandIntentGateTaskStore) Put(ctx context.Context, req taskapi.PutRequest) (*taskapi.Entry, error) {
	persisted, err := s.sagaTaskStore.Put(ctx, req)
	if err != nil {
		return nil, err
	}
	block := false
	if req.Entry != nil && req.Entry.Kind == taskapi.KindCommand && taskStringValue(req.Entry.Metadata["command_phase"]) == commandPhaseIntent {
		s.once.Do(func() {
			block = true
			close(s.committed)
		})
	}
	if block {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.release:
		}
	}
	return persisted, nil
}

func (s *commandTerminalGateTaskStore) Put(ctx context.Context, req taskapi.PutRequest) (*taskapi.Entry, error) {
	block := false
	if req.Entry != nil && req.Entry.Kind == taskapi.KindCommand && !req.Entry.Running && req.Entry.State == taskapi.StateCancelled {
		s.once.Do(func() {
			block = true
			close(s.started)
		})
	}
	if block {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.release:
		}
		if s.err != nil {
			return nil, s.err
		}
	}
	return s.sagaTaskStore.Put(ctx, req)
}

func (s *fenceContendedBackfillTaskStore) Get(ctx context.Context, taskID string) (*taskapi.Entry, error) {
	s.mu.Lock()
	if s.contended {
		entry := taskapi.CloneEntry(s.authoritative)
		s.mu.Unlock()
		return entry, nil
	}
	s.mu.Unlock()
	return s.Store.Get(ctx, taskID)
}

func (s *fenceContendedBackfillTaskStore) Put(context.Context, taskapi.PutRequest) (*taskapi.Entry, error) {
	s.mu.Lock()
	s.contended = true
	s.putCalls++
	sessionID := s.authoritative.Session.SessionID
	s.mu.Unlock()
	return nil, &session.FenceConflictError{
		SessionID: sessionID,
		Detail:    "another live owner holds the lease",
	}
}

func (s *fenceContendedBackfillTaskStore) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putCalls
}

type commandStartProbeRuntime struct {
	*yieldProbeSandboxRuntime
	mu       sync.Mutex
	starts   int
	handle   sandbox.Session
	startErr error
	output   []sandbox.OutputChunk
}

func (r *commandStartProbeRuntime) Start(_ context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	r.mu.Lock()
	r.starts++
	r.mu.Unlock()
	if req.OnOutput != nil {
		for _, chunk := range r.output {
			req.OnOutput(chunk)
		}
	}
	return r.handle, r.startErr
}

func (r *commandStartProbeRuntime) OpenSession(string) (sandbox.Session, error) {
	return r.handle, nil
}

func (r *commandStartProbeRuntime) OpenSessionRef(sandbox.SessionRef) (sandbox.Session, error) {
	return r.handle, nil
}

func (r *commandStartProbeRuntime) startCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

type commandTerminateProbeSession struct {
	*yieldProbeSandboxSession
	mu           sync.Mutex
	calls        int
	err          error
	leaveRunning bool
}

func (s *commandTerminateProbeSession) Terminate(context.Context) error {
	s.mu.Lock()
	s.calls++
	err := s.err
	s.mu.Unlock()
	if err == nil && s.statusRunning != nil && !s.leaveRunning {
		*s.statusRunning = false
	}
	return err
}

func (s *commandTerminateProbeSession) terminateCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type commandWriteProbeSession struct {
	*yieldProbeSandboxSession
	mu     sync.Mutex
	writes int
}

func (s *commandWriteProbeSession) Status(ctx context.Context) (sandbox.SessionStatus, error) {
	status, err := s.yieldProbeSandboxSession.Status(ctx)
	status.SupportsInput = status.Running
	return status, err
}

func (s *commandWriteProbeSession) WriteInput(context.Context, []byte) error {
	s.mu.Lock()
	s.writes++
	s.mu.Unlock()
	return nil
}

func (s *commandWriteProbeSession) writeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

type commandBlockingWaitSession struct {
	*yieldProbeSandboxSession
	waitStarted chan struct{}
	waitRelease chan struct{}
	startedOnce sync.Once
}

func (s *commandBlockingWaitSession) Wait(ctx context.Context, _ time.Duration) (sandbox.SessionStatus, error) {
	s.startedOnce.Do(func() {
		close(s.waitStarted)
	})
	select {
	case <-ctx.Done():
		return sandbox.SessionStatus{}, ctx.Err()
	case <-s.waitRelease:
		return s.Status(ctx)
	}
}

func TestCommandTaskEntryMetadataKeepsObservationDeltaOutOfDurableTaskState(t *testing.T) {
	t.Parallel()

	got := commandTaskEntryMetadata(map[string]any{
		"output_cursor":              int64(12),
		"model_output_cursor":        int64(12),
		"output_start_cursor":        int64(6),
		"output_delta":               "exact bytes",
		"output_checkpoint_coherent": true,
	}, true)
	if got["output_cursor"] != int64(12) || got["model_output_cursor"] != int64(12) {
		t.Fatalf("durable cursors = %#v, want running absolute cursors", got)
	}
	if _, ok := got["output_start_cursor"]; ok {
		t.Fatalf("durable metadata contains observation start: %#v", got)
	}
	if _, ok := got["output_delta"]; ok {
		t.Fatalf("durable metadata contains observation delta: %#v", got)
	}

	incoherent := commandTaskEntryMetadata(map[string]any{
		"output_cursor":              int64(12),
		"model_output_cursor":        int64(12),
		"output_checkpoint_coherent": false,
	}, true)
	if _, ok := incoherent["output_cursor"]; ok {
		t.Fatalf("incoherent metadata contains output_cursor: %#v", incoherent)
	}
	if _, ok := incoherent["model_output_cursor"]; ok {
		t.Fatalf("incoherent metadata contains model_output_cursor: %#v", incoherent)
	}

	gap := commandTaskEntryMetadata(map[string]any{
		"output_cursor":               int64(42),
		"model_output_cursor":         int64(42),
		"output_checkpoint_available": true,
		"output_checkpoint_coherent":  false,
		"output_recovery_gap":         true,
	}, true)
	if gap["output_cursor"] != int64(42) || gap["model_output_cursor"] != int64(42) {
		t.Fatalf("gap resume metadata lost monotonic presentation cursor: %#v", gap)
	}

	terminal := commandTaskEntryMetadata(map[string]any{
		"output_cursor":               int64(42),
		"model_output_cursor":         int64(42),
		commandStreamOutputCursorMeta: int64(64),
	}, false)
	if _, ok := terminal["output_cursor"]; ok {
		t.Fatalf("terminal metadata contains model resume cursor: %#v", terminal)
	}
	if terminal[commandStreamOutputCursorMeta] != int64(64) {
		t.Fatalf("terminal metadata lost stream replay cursor: %#v", terminal)
	}
}

func TestStartCommandSynchronousOutputBeforeFirstObservationResumesFromDurableStore(t *testing.T) {
	t.Parallel()

	const (
		parentCall = "sync-output-before-first-observation"
		early      = "early\n"
		later      = "later\n"
	)
	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newFileTaskStoreForTest(t)
	runtime.tasks.store = store
	running := true
	handle := &commandBlockingWaitSession{
		yieldProbeSandboxSession: &yieldProbeSandboxSession{
			statusRunning: &running,
			stdout:        early,
		},
		waitStarted: make(chan struct{}),
		waitRelease: make(chan struct{}),
	}
	backend := newCommandStartProbe(handle, nil)
	backend.output = []sandbox.OutputChunk{{
		Stream: "stdout",
		Text:   early,
		Cursor: int64(len([]byte(early))),
	}}
	taskID, err := taskIDForOperation(activeSession.SessionRef, parentCall)
	if err != nil {
		t.Fatal(err)
	}
	type startResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	started := make(chan startResult, 1)
	go func() {
		snapshot, startErr := runtime.tasks.StartCommand(
			context.Background(),
			activeSession,
			activeSession.SessionRef,
			backend,
			taskapi.CommandStartRequest{
				Command:    "interactive",
				Workdir:    activeSession.CWD,
				ParentCall: parentCall,
				Yield:      time.Minute,
			},
		)
		started <- startResult{snapshot: snapshot, err: startErr}
	}()
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(handle.waitRelease)
		})
	}
	defer release()
	select {
	case <-handle.waitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("StartCommand did not reach the post-persistence wait")
	}

	entry, err := store.Get(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	outputCursor, outputKnown := taskInt64Value(entry.Metadata["output_cursor"])
	modelCursor, modelKnown := taskInt64Value(entry.Metadata["model_output_cursor"])
	if entry.StdoutCursor != 0 || !outputKnown || !modelKnown || outputCursor != 0 || modelCursor != 0 {
		t.Fatalf(
			"pre-observation durable checkpoint = stdout %d output %d/%v model %d/%v, want previous zero resume point",
			entry.StdoutCursor,
			outputCursor,
			outputKnown,
			modelCursor,
			modelKnown,
		)
	}
	if replayCursor, ok := taskInt64Value(entry.Metadata[commandStreamOutputCursorMeta]); !ok || replayCursor != int64(len([]byte(early))) {
		t.Fatalf("running stream replay cursor = %d/%v, want ingested %d", replayCursor, ok, len([]byte(early)))
	}

	handle.stdout = early + later
	restarted := newTaskRuntime(runtime, store)
	restarted.registerSandboxRuntime(backend)
	reloaded, err := restarted.lookupCommandCanonical(context.Background(), activeSession.SessionRef, taskID)
	if err != nil {
		t.Fatalf("lookupCommandCanonical() after restart error = %v", err)
	}
	if reloaded == nil || reloaded.session == nil {
		t.Fatalf("lookupCommandCanonical() = %#v, want reattached command producer", reloaded)
	}
	release()
	result := <-started
	if result.err != nil {
		t.Fatalf("StartCommand() error = %v", result.err)
	}
}

func newCommandStartProbe(handle sandbox.Session, startErr error) *commandStartProbeRuntime {
	return &commandStartProbeRuntime{
		yieldProbeSandboxRuntime: &yieldProbeSandboxRuntime{}, handle: handle, startErr: startErr,
	}
}

func TestStartCommandRetryUsesStableParentCallIdentity(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	req := taskapi.CommandStartRequest{Command: "sleep 60", Workdir: activeSession.CWD, ParentCall: "call-stable", Yield: 0}
	first, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Ref.TaskID == "" || second.Ref.TaskID != first.Ref.TaskID || backend.startCalls() != 1 {
		t.Fatalf("first/second/start calls = %#v/%#v/%d, want stable id and one Start", first.Ref, second.Ref, backend.startCalls())
	}
}

func TestStartCommandRetryRollsForwardDurableIntentAfterClaimFailure(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	store.failOnPut = 2 // intent commits; the first effect claim does not.
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	req := taskapi.CommandStartRequest{Command: "sleep 60", ParentCall: "intent-roll-forward", Yield: 0}

	first, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, req)
	if err == nil || first.Ref.TaskID == "" || first.State != taskapi.StatePrepared || backend.startCalls() != 0 {
		t.Fatalf("first StartCommand() = %#v, %v starts=%d; want durable prepared intent and no effect", first, err, backend.startCalls())
	}
	second, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Ref.TaskID != first.Ref.TaskID || backend.startCalls() != 1 || !second.Running {
		t.Fatalf("second StartCommand() = %#v starts=%d; want one roll-forward Start", second, backend.startCalls())
	}
}

func TestCommandTaskWaitJoinsCommandStartAfterDurableIntent(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newCommandIntentGateTaskStore()
	runtime.tasks.store = store
	commandSession := newConcurrentCommandWaitSession()
	backend := newCommandStartProbe(commandSession, nil)
	const parentCall = "wait-during-intent-handoff"
	taskID, err := taskIDForOperation(activeSession.SessionRef, parentCall)
	if err != nil {
		t.Fatal(err)
	}
	type commandStartResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	startDone := make(chan commandStartResult, 1)
	go func() {
		snapshot, startErr := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
			Command: "sleep 60", Workdir: activeSession.CWD, ParentCall: parentCall, Yield: 0,
		})
		startDone <- commandStartResult{snapshot: snapshot, err: startErr}
	}()
	select {
	case <-store.committed:
	case <-time.After(2 * time.Second):
		t.Fatal("command intent was not durably committed")
	}

	const yield = 750 * time.Millisecond
	type taskControlResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	waitDone := make(chan taskControlResult, 1)
	go func() {
		snapshot, waitErr := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
			TaskID: taskID, Yield: yield, Principal: session.ActorKindController,
		})
		waitDone <- taskControlResult{snapshot: snapshot, err: waitErr}
	}()
	select {
	case result := <-waitDone:
		t.Fatalf("Task wait returned before command intent handoff: %#v, %v", result.snapshot, result.err)
	case <-time.After(40 * time.Millisecond):
	}
	close(store.release)

	select {
	case observedYield := <-commandSession.waitStarted:
		if observedYield <= 0 || observedYield >= yield {
			t.Fatalf("sandbox Wait() yield = %v, want positive remainder below total %v", observedYield, yield)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Task wait did not continue onto the attached sandbox Session")
	}
	if err := commandSession.Terminate(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-waitDone:
		if result.err != nil || result.snapshot.Running {
			t.Fatalf("Task wait after intent handoff = %#v, %v; want terminal observation", result.snapshot, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Task wait did not return after sandbox termination")
	}
	select {
	case result := <-startDone:
		if result.err != nil || !result.snapshot.Running || backend.startCalls() != 1 {
			t.Fatalf("StartCommand() = %#v, %v starts=%d; want one running command", result.snapshot, result.err, backend.startCalls())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartCommand() did not finish after releasing the intent gate")
	}
}

func TestCommandTaskWaitIntentClaimTimeoutReturnsDurablePreparedState(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newCommandIntentGateTaskStore()
	runtime.tasks.store = store
	commandSession := newConcurrentCommandWaitSession()
	backend := newCommandStartProbe(commandSession, nil)
	const parentCall = "wait-intent-timeout"
	taskID, err := taskIDForOperation(activeSession.SessionRef, parentCall)
	if err != nil {
		t.Fatal(err)
	}
	type commandStartResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	startDone := make(chan commandStartResult, 1)
	go func() {
		snapshot, startErr := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
			Command: "sleep 60", Workdir: activeSession.CWD, ParentCall: parentCall, Yield: 0,
		})
		startDone <- commandStartResult{snapshot: snapshot, err: startErr}
	}()
	select {
	case <-store.committed:
	case <-time.After(2 * time.Second):
		t.Fatal("command intent was not durably committed")
	}

	const yield = 120 * time.Millisecond
	waitStarted := time.Now()
	snapshot, err := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: taskID, Yield: yield, Principal: session.ActorKindController,
	})
	elapsed := time.Since(waitStarted)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed < yield/2 || elapsed >= time.Second {
		t.Fatalf("Task wait elapsed = %v, want bounded near %v", elapsed, yield)
	}
	if snapshot.State != taskapi.StatePrepared || snapshot.Running || taskStringValue(snapshot.Metadata["command_phase"]) != commandPhaseIntent {
		t.Fatalf("Task wait snapshot = %#v, want durable prepared intent", snapshot)
	}
	if backend.startCalls() != 0 {
		t.Fatalf("sandbox Start() calls = %d before producer release, want zero", backend.startCalls())
	}

	close(store.release)
	select {
	case result := <-startDone:
		if result.err != nil || !result.snapshot.Running || backend.startCalls() != 1 {
			t.Fatalf("StartCommand() = %#v, %v starts=%d; want one running command", result.snapshot, result.err, backend.startCalls())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartCommand() did not finish after releasing the intent gate")
	}
	if err := commandSession.Terminate(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCommandTaskWaitOnDurableIntentDoesNotStartCommand(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	store.failOnPut = 2 // intent commits; the first effect claim does not.
	runtime.tasks.store = store
	running := true
	commandSession := &yieldProbeSandboxSession{statusRunning: &running}
	backend := newCommandStartProbe(commandSession, nil)
	started, startErr := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", Workdir: activeSession.CWD, ParentCall: "wait-orphan-intent", Yield: 0,
	})
	if startErr == nil || started.State != taskapi.StatePrepared || started.Running || backend.startCalls() != 0 {
		t.Fatalf("StartCommand() = %#v, %v starts=%d; want durable intent without effect", started, startErr, backend.startCalls())
	}

	waitStarted := time.Now()
	snapshot, err := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: started.Ref.TaskID, Yield: time.Second, Principal: session.ActorKindController,
	})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(waitStarted); elapsed >= 500*time.Millisecond {
		t.Fatalf("Task wait elapsed = %v, want immediate durable intent observation", elapsed)
	}
	if snapshot.State != taskapi.StatePrepared || snapshot.Running || taskStringValue(snapshot.Metadata["command_phase"]) != commandPhaseIntent {
		t.Fatalf("Task wait snapshot = %#v, want prepared intent", snapshot)
	}
	if backend.startCalls() != 0 {
		t.Fatalf("Task wait issued sandbox Start(); calls=%d, want zero", backend.startCalls())
	}
}

func TestStartCommandWaitErrorReturnsStableTaskAndPreservesUnknownOutcome(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	waitErr := errors.New("wait outcome unknown")
	statusErr := errors.New("status outcome unknown")
	handle := &yieldProbeSandboxSession{
		waitErr: waitErr, statusErr: statusErr, terminateErr: errors.New("terminate outcome unknown"),
	}
	backend := newCommandStartProbe(handle, nil)
	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "wait-status-unknown", Yield: 0,
	})
	if !errors.Is(err, waitErr) || !errors.Is(err, statusErr) {
		t.Fatalf("StartCommand() error = %v, want wait and status uncertainty", err)
	}
	if snapshot.Ref.TaskID == "" || snapshot.State != taskapi.StateUnknownOutcome || snapshot.Running {
		t.Fatalf("StartCommand() snapshot = %#v, want terminal durable unknown outcome", snapshot)
	}
	if handle.terminated {
		t.Fatal("transient Wait/Status uncertainty must not issue an unconfirmed Terminate")
	}
	entry, getErr := store.Get(context.Background(), snapshot.Ref.TaskID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if entry.State != taskapi.StateUnknownOutcome || entry.Running || taskStringValue(entry.Metadata["command_phase"]) != commandPhaseUnknown {
		t.Fatalf("durable entry = %#v, want retained terminal unknown command", entry)
	}
	runtime.tasks.mu.RLock()
	retained := runtime.tasks.tasks[snapshot.Ref.TaskID]
	runtime.tasks.mu.RUnlock()
	if retained == nil || retained.session == nil {
		t.Fatal("live command handle was discarded while outcome was uncertain")
	}
}

func TestStartCommandTransientWaitErrorReturnsPersistedTaskID(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	waitErr := errors.New("transient wait failure")
	handle := &yieldProbeSandboxSession{waitErr: waitErr, statusRunning: &running}
	backend := newCommandStartProbe(handle, nil)
	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "transient-wait", Yield: 0,
	})
	if !errors.Is(err, waitErr) || snapshot.Ref.TaskID == "" || snapshot.State != taskapi.StateRunning || !snapshot.Running {
		t.Fatalf("StartCommand() = %#v, %v; want stable running snapshot with TaskID", snapshot, err)
	}
}

func TestStartCommandCallbackTerminalDoesNotReadRecoveryOutput(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := false
	readErr := errors.New("terminal output temporarily unavailable")
	handle := &yieldProbeSandboxSession{
		statusRunning: &running,
		readErr:       readErr,
		result: sandbox.CommandResult{
			Stdout: "done", ExitCode: 0, Backend: sandbox.BackendHost,
		},
	}
	backend := newCommandStartProbe(handle, nil)
	backend.output = []sandbox.OutputChunk{{
		Stream: "stdout", Text: "done", Cursor: int64(len("done")),
	}}
	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "printf done", ParentCall: "read-output-unknown", Yield: 0,
	})
	if err != nil {
		t.Fatalf("StartCommand() error = %v, want callback-backed completion", err)
	}
	if snapshot.Ref.TaskID == "" || snapshot.State != taskapi.StateCompleted || snapshot.Running {
		t.Fatalf("StartCommand() snapshot = %#v, want terminal completed task", snapshot)
	}
	if got, _ := snapshot.Result["result"].(string); got != "done" {
		t.Fatalf("StartCommand() result = %q, want callback-backed output", got)
	}
	entry, getErr := store.Get(context.Background(), snapshot.Ref.TaskID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if entry.State != taskapi.StateCompleted || entry.Running {
		t.Fatalf("durable entry = %#v, want completed callback-backed command", entry)
	}
}

func TestStartCommandPersistsCleanupTerminalAndReturnsTaskID(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	store.failOnPut = 3
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "cleanup-terminal",
	})
	if err == nil || snapshot.Ref.TaskID == "" {
		t.Fatalf("StartCommand() = %#v, %v; want reachable cleanup failure", snapshot, err)
	}
	if handle.terminateCalls() != 1 {
		t.Fatalf("Terminate calls = %d, want 1", handle.terminateCalls())
	}
	entry, getErr := store.Get(context.Background(), snapshot.Ref.TaskID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if entry.State != taskapi.StateFailed || entry.Running || taskStringValue(entry.Metadata["command_phase"]) != commandPhaseStartFailed {
		t.Fatalf("cleanup entry = %#v, want durable failed terminal", entry)
	}
}

func TestStartCommandCleansUpLiveSessionReturnedWithError(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	startErr := errors.New("backend reported failure with live session")
	backend := newCommandStartProbe(handle, startErr)
	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "live-error",
	})
	if !errors.Is(err, startErr) || snapshot.Ref.TaskID == "" || handle.terminateCalls() != 1 {
		t.Fatalf("StartCommand() = %#v, %v terminate=%d", snapshot, err, handle.terminateCalls())
	}
	entry, getErr := store.Get(context.Background(), snapshot.Ref.TaskID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if entry.State != taskapi.StateFailed || entry.Running {
		t.Fatalf("live-error cleanup entry = %#v", entry)
	}
}

func TestStartCommandCleanupKeepsUnconfirmedExitUnknown(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"start", "persistence"} {
		t.Run(failure, func(t *testing.T) {
			_, active, runtime := newRuntimeRunCommandToolTestHarness(t)
			store := newSagaTaskStore()
			runtime.tasks.store = store
			var startErr error
			if failure == "persistence" {
				store.failOnPut = 3
			} else {
				startErr = errors.New("backend returned an error with a live command")
			}
			running := true
			process := &commandTerminateProbeSession{
				yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running},
				leaveRunning:             true,
			}
			handle := &commandStartupCleanupProbe{commandTerminateProbeSession: process}
			lifecycle := &recordingProducerLifecycle{}
			runtime.taskOutput = lifecycle
			backend := newCommandStartProbe(handle, startErr)
			req := taskapi.CommandStartRequest{Command: "probe", ParentCall: "cleanup-exit"}
			got, err := runtime.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if err == nil || got.Ref.TaskID == "" || got.State != taskapi.StateUnknownOutcome {
				t.Fatalf("StartCommand() = %+v, %v; want original Task with unknown exit", got, err)
			}
			if got.SupportsInput {
				t.Fatalf("startup cleanup enabled stdin: %+v", got)
			}
			handle.assertWaits(t, 10*time.Millisecond)
			entry, err := store.Get(t.Context(), got.Ref.TaskID)
			if err != nil || entry.State != taskapi.StateUnknownOutcome || entry.Terminal.SessionID != handle.Ref().SessionID {
				t.Fatalf("persisted cleanup = %+v, %v; want original command identity and unknown exit", entry, err)
			}
			again, err := runtime.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if err != nil || again.Ref.TaskID != got.Ref.TaskID || backend.startCalls() != 1 || handle.terminateCalls() != 1 {
				t.Fatalf("retry = %+v, %v, starts=%d, terminates=%d", again, err, backend.startCalls(), handle.terminateCalls())
			}
			ref := taskapi.TerminalRef{SessionID: active.SessionID, TaskID: got.Ref.TaskID, TerminalID: got.Ref.TerminalID}
			if err := runtime.Terminals().Release(t.Context(), ref); err != nil || handle.terminateCalls() != 2 {
				t.Fatalf("Terminal.Release() = %v, original handle Terminate calls = %d; want 2", err, handle.terminateCalls())
			}
			observed, err := runtime.Terminals().Read(t.Context(), ref)
			if err != nil || !observed.Running || observed.SupportsInput || observed.State != string(taskapi.StateUnknownOutcome) {
				t.Fatalf("Terminal.Read() = %+v, %v; want cleanup pending with stdin disabled", observed, err)
			}
			control := taskapi.ControlRequest{TaskID: got.Ref.TaskID, Principal: session.ActorKindUser, Input: "unsafe input"}
			if _, err := runtime.tasks.Write(t.Context(), active.SessionRef, control); err == nil || handle.writes != 0 {
				t.Fatalf("Write() = %v, backend writes=%d; want stdin denied", err, handle.writes)
			}
			if len(lifecycle.events) != 0 {
				t.Fatalf("output closed before proof of exit: %+v", lifecycle.events)
			}
			// Terminate has returned twice. Only now does the original process exit.
			running = false
			final, err := runtime.tasks.Wait(t.Context(), active.SessionRef, control)
			if err != nil || final.Ref != got.Ref || final.State != taskapi.StateFailed || final.Running || final.SupportsInput {
				t.Fatalf("late exit = %+v, %v; want startup failure on original Task", final, err)
			}
			if startErr != nil && final.Result["error"] != startErr.Error() {
				t.Fatalf("late exit lost startup error: %+v", final.Result)
			}
			entry, err = store.Get(t.Context(), got.Ref.TaskID)
			if err != nil || entry.State != taskapi.StateFailed || entry.Terminal.SessionID != handle.Ref().SessionID {
				t.Fatalf("persisted late exit = %+v, %v; want startup failure and original identity", entry, err)
			}
			if len(lifecycle.events) != 1 || !lifecycle.events[0].Closed || lifecycle.events[0].State != string(taskapi.StateFailed) {
				t.Fatalf("terminal output = %+v; want one startup failure after exit", lifecycle.events)
			}
			if err := runtime.Terminals().Release(t.Context(), ref); err != nil || handle.terminateCalls() != 2 || backend.startCalls() != 1 {
				t.Fatalf("release after exit = %v, terminates=%d starts=%d", err, handle.terminateCalls(), backend.startCalls())
			}
		})
	}
}

type commandStartupCleanupProbe struct {
	*commandTerminateProbeSession
	writes int
}

func (s *commandStartupCleanupProbe) Status(ctx context.Context) (sandbox.SessionStatus, error) {
	status, err := s.commandTerminateProbeSession.Status(ctx)
	status.SupportsInput = status.Running
	return status, err
}

func (s *commandStartupCleanupProbe) WriteInput(context.Context, []byte) error {
	s.writes++
	return nil
}

func TestStartCommandCleanupUsesSettledStatusAfterCleanupError(t *testing.T) {
	t.Parallel()
	cleanupErr := errors.New("sandbox cleanup reply failed")
	for _, tc := range []struct {
		name         string
		terminateErr error
		waitErr      error
		running      bool
	}{
		{name: "terminate", terminateErr: cleanupErr},
		{name: "wait", waitErr: cleanupErr, running: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, active, runtime := newRuntimeRunCommandToolTestHarness(t)
			store := newSagaTaskStore()
			runtime.tasks.store = store
			running := tc.running
			handle := &commandTerminateProbeSession{
				yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running, waitErr: tc.waitErr},
				err:                      tc.terminateErr,
			}
			startErr := errors.New("start returned a session and an error")
			backend := newCommandStartProbe(handle, startErr)
			req := taskapi.CommandStartRequest{Command: "probe", ParentCall: "settled-cleanup"}
			got, err := runtime.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if got.State != taskapi.StateFailed || got.Running || !isCommandToolError(err) ||
				!errors.Is(err, startErr) || !errors.Is(err, cleanupErr) {
				t.Fatalf("StartCommand() = %+v, %v; want settled start failure with both errors", got, err)
			}
			entry, err := store.Get(t.Context(), got.Ref.TaskID)
			if err != nil || entry.State != taskapi.StateFailed || entry.Running ||
				entry.Terminal.SessionID != handle.Ref().SessionID {
				t.Fatalf("persisted cleanup = %+v, %v; want settled failure with original identity", entry, err)
			}
			again, err := runtime.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
			if err != nil || again.Ref.TaskID != got.Ref.TaskID || backend.startCalls() != 1 || handle.terminateCalls() != 1 {
				t.Fatalf("retry = %+v, %v, starts=%d, terminates=%d", again, err, backend.startCalls(), handle.terminateCalls())
			}
		})
	}
}

func TestCommandCancelClaimPreventsRepeatedTerminate(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	started, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "cancel-once",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := taskapi.ControlRequest{TaskID: started.Ref.TaskID, Principal: session.ActorKindUser}
	if _, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, req); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, req); err != nil {
		t.Fatal(err)
	}
	if handle.terminateCalls() != 1 {
		t.Fatalf("Terminate calls = %d, want exactly 1", handle.terminateCalls())
	}
}

type delayedExitCommandSession struct {
	*commandTerminateProbeSession
	exited     chan struct{}
	dispatched chan struct{}
}

func (s *delayedExitCommandSession) Status(ctx context.Context) (sandbox.SessionStatus, error) {
	status, err := s.commandTerminateProbeSession.Status(ctx)
	select {
	case <-s.exited:
		status.Running = false
		status.ExitCode = -1
	default:
	}
	return status, err
}

func (s *delayedExitCommandSession) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-s.exited:
		case <-timer.C:
		case <-ctx.Done():
			return sandbox.SessionStatus{}, ctx.Err()
		}
	}
	return s.Status(ctx)
}

func (s *delayedExitCommandSession) Terminate(ctx context.Context) error {
	err := s.commandTerminateProbeSession.Terminate(ctx)
	if s.dispatched == nil {
		return err
	}
	close(s.dispatched)
	<-ctx.Done()
	return ctx.Err()
}

func TestTaskCancelCallerLeavesBeforeOriginalCommandExits(t *testing.T) {
	_, active, rt := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	rt.tasks.store = store
	handle := &delayedExitCommandSession{
		commandTerminateProbeSession: &commandTerminateProbeSession{
			yieldProbeSandboxSession: &yieldProbeSandboxSession{result: sandbox.CommandResult{ExitCode: -1}},
		},
		exited: make(chan struct{}), dispatched: make(chan struct{}),
	}
	var exit sync.Once
	t.Cleanup(func() { exit.Do(func() { close(handle.exited) }) })
	backend := newCommandStartProbe(handle, nil)
	started, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "fixture", OperationID: "caller-left",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	replied := make(chan error, 1)
	go func() {
		_, err := rt.tasks.Cancel(ctx, active.SessionRef, taskapi.ControlRequest{
			TaskID: started.Ref.TaskID, Principal: session.ActorKindUser,
		})
		replied <- err
	}()
	select {
	case <-handle.dispatched:
		cancel()
	case <-ctx.Done():
		t.Fatal("Terminate was not dispatched")
	}
	select {
	case err := <-replied:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Cancel() = %v, want caller cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel did not return before the backend exit")
	}
	entry, err := store.Get(t.Context(), started.Ref.TaskID)
	if err != nil || !entry.Running || taskStringValue(entry.Metadata["command_phase"]) != commandPhaseCancelUnknown {
		t.Fatalf("pending entry = %+v, %v", entry, err)
	}

	exit.Do(func() { close(handle.exited) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		entry, err = store.Get(t.Context(), started.Ref.TaskID)
		if err != nil || !entry.Running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || entry.Running || entry.State != taskapi.StateCancelled || entry.Terminal != started.Terminal {
		t.Fatalf("original durable Task did not settle: %+v, %v", entry, err)
	}
	if handle.terminateCalls() != 1 || backend.startCalls() != 1 {
		t.Fatalf("effects = %d starts and %d terminations, want one each", backend.startCalls(), handle.terminateCalls())
	}
}

type commandCancelReadSession struct {
	*delayedExitCommandSession
	waiting      chan struct{}
	reloading    chan struct{}
	resumeReload chan struct{}
	waitOnce     sync.Once
	pauseReload  atomic.Bool
}

func (s *commandCancelReadSession) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout > 0 {
		s.waitOnce.Do(func() { close(s.waiting) })
	}
	return s.delayedExitCommandSession.Wait(ctx, timeout)
}

func (s *commandCancelReadSession) Terminal() sandbox.TerminalRef {
	if s.pauseReload.CompareAndSwap(true, false) {
		close(s.reloading)
		<-s.resumeReload
	}
	return s.delayedExitCommandSession.Terminal()
}

func TestTaskCancelObserverWithConcurrentRead(t *testing.T) {
	_, active, rt := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	rt.tasks.store = store
	handle := &commandCancelReadSession{
		delayedExitCommandSession: &delayedExitCommandSession{
			commandTerminateProbeSession: &commandTerminateProbeSession{
				yieldProbeSandboxSession: &yieldProbeSandboxSession{result: sandbox.CommandResult{ExitCode: -1}},
				err:                      sandbox.ErrSessionExitPending,
			},
			exited: make(chan struct{}),
		},
		waiting: make(chan struct{}), reloading: make(chan struct{}), resumeReload: make(chan struct{}),
	}
	confirmExit := sync.OnceFunc(func() { close(handle.exited) })
	resumeReload := sync.OnceFunc(func() { close(handle.resumeReload) })
	t.Cleanup(confirmExit)
	t.Cleanup(resumeReload)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	backend := newCommandStartProbe(handle, nil)
	started, err := rt.tasks.StartCommand(ctx, active, active.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "fixture", OperationID: "cancel-concurrent-read",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := taskapi.ControlRequest{TaskID: started.Ref.TaskID, Principal: session.ActorKindUser}
	if _, err := rt.tasks.Cancel(ctx, active.SessionRef, req); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handle.waiting:
	case <-ctx.Done():
		t.Fatal("cancel observer did not wait on the backend")
	}

	handle.pauseReload.Store(true)
	readDone := make(chan error, 1)
	go func() {
		_, err := rt.tasks.Read(ctx, active.SessionRef, req)
		readDone <- err
	}()
	select {
	case <-handle.reloading:
	case <-ctx.Done():
		t.Fatal("Task.read did not reach durable adoption")
	}

	// The read holds the Task claim and is about to adopt the durable state.
	// Release both paths so exit confirmation can contend with that adoption.
	confirmExit()
	resumeReload()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Task.read did not finish")
	}

	entry, err := store.Get(ctx, started.Ref.TaskID)
	if err != nil || entry.Running || entry.State != taskapi.StateCancelled || entry.Terminal != started.Terminal {
		t.Fatalf("original durable Task did not settle: %+v, %v", entry, err)
	}
	if handle.terminateCalls() != 1 || backend.startCalls() != 1 {
		t.Fatalf("effects = %d starts and %d terminations, want one each", backend.startCalls(), handle.terminateCalls())
	}
}

func TestTaskCancelKeepsOriginalCommandUntilExitConfirmed(t *testing.T) {
	_, active, rt := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	rt.tasks.store = store
	handle := &delayedExitCommandSession{
		commandTerminateProbeSession: &commandTerminateProbeSession{
			yieldProbeSandboxSession: &yieldProbeSandboxSession{result: sandbox.CommandResult{ExitCode: -1}},
			err:                      sandbox.ErrSessionExitPending,
		},
		exited: make(chan struct{}),
	}
	var signal sync.Once
	t.Cleanup(func() { signal.Do(func() { close(handle.exited) }) })
	backend := newCommandStartProbe(handle, nil)
	req := taskapi.CommandStartRequest{Command: "fixture", OperationID: "pending-tree"}
	started, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
	if err != nil {
		t.Fatal(err)
	}
	taskTool := runtimeTaskTool{base: tasktool.New(), sessionRef: active.SessionRef, tasks: rt.tasks}
	for _, action := range []string{"cancel", "wait", "cancel"} {
		args := map[string]any{"action": action, "handle": started.Handle}
		if action == "wait" {
			args["yield_time_ms"] = 0
		}
		result := callRuntimeTaskTool(t, taskTool, args)
		state := testToolResultPayload(t, result)["state"]
		if state != string(taskapi.StateRunning) && state != "in_progress" {
			t.Fatalf("Task.%s settled before process exit: %v", action, state)
		}
		entry, err := store.Get(t.Context(), started.Ref.TaskID)
		if err != nil || !entry.Running || entry.State != taskapi.StateRunning || entry.Terminal != started.Terminal {
			t.Fatalf("Task.%s durable entry = %+v, %v", action, entry, err)
		}
	}
	signal.Do(func() { close(handle.exited) })
	// Inspect only the store; another Task.read/wait would mask the missing
	// producer reconciliation this test is meant to catch.
	deadline := time.Now().Add(5 * time.Second)
	for {
		entry, err := store.Get(t.Context(), started.Ref.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if !entry.Running && entry.State == taskapi.StateCancelled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("original Task did not settle after producer exit: %+v", entry)
		}
		time.Sleep(10 * time.Millisecond)
	}
	waited := callRuntimeTaskTool(t, taskTool, map[string]any{"action": "wait", "handle": started.Handle, "yield_time_ms": 0})
	if got := testToolResultPayload(t, waited)["state"]; got != string(taskapi.StateCancelled) {
		t.Fatalf("Task.wait after process exit = %v", got)
	}
	again, err := rt.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, req)
	if err != nil || again.Ref != started.Ref || again.State != taskapi.StateCancelled || backend.startCalls() != 1 || handle.terminateCalls() != 1 {
		t.Fatalf("same operation = %+v, %v, starts=%d cancels=%d", again, err, backend.startCalls(), handle.terminateCalls())
	}
}

func TestCommandCancelClaimSurvivesTerminateErrorWithoutRepeatingEffect(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	terminateErr := errors.New("terminate outcome unknown")
	handle := &commandTerminateProbeSession{
		yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}, err: terminateErr,
	}
	backend := newCommandStartProbe(handle, nil)
	started, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "cancel-claim-error",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := taskapi.ControlRequest{TaskID: started.Ref.TaskID, Principal: session.ActorKindUser}
	if _, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, req); !errors.Is(err, terminateErr) {
		t.Fatalf("first Cancel() error = %v, want %v", err, terminateErr)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, req); err != nil {
			t.Fatalf("retry Cancel(%d) error = %v", attempt, err)
		}
	}
	taskTool := runtimeTaskTool{base: tasktool.New(), sessionRef: activeSession.SessionRef, tasks: runtime.tasks}
	waited := testToolResultPayload(t, callRuntimeTaskTool(t, taskTool, map[string]any{
		"action": "wait", "handle": started.Handle, "yield_time_ms": 0,
	}))
	if waited["state"] != "in_progress" || waited["error"] != terminateErr.Error() || waited["exit_code"] != nil {
		t.Errorf("original handle lost unconfirmed termination: %#v", waited)
	}
	if handle.terminateCalls() != 1 {
		t.Fatalf("Terminate calls = %d, want one claimed external effect", handle.terminateCalls())
	}
	entry, err := store.Get(context.Background(), started.Ref.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Result["error"] != terminateErr.Error() {
		t.Errorf("durable cancel diagnostic = %#v", entry.Result)
	}
	if !entry.Running || entry.State != taskapi.StateRunning || taskStringValue(entry.Metadata["command_phase"]) != commandPhaseCancelUnknown {
		t.Fatalf("durable command phase = %#v, want uncertain cancel effect retained", entry.Metadata["command_phase"])
	}
}

func TestCommandCancelClaimRollsForwardAfterCacheLoss(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	started, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "cancel-crash-recovery", Yield: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(context.Background(), started.Ref.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	entry.State = taskapi.StateUnknownOutcome
	entry.Running = true
	entry.Metadata["state"] = string(taskapi.StateUnknownOutcome)
	entry.Metadata["running"] = true
	entry.Metadata["command_phase"] = commandPhaseCancelClaimed
	entry.Result = map[string]any{"state": string(taskapi.StateUnknownOutcome)}
	if _, err := store.Put(context.Background(), taskapi.PutRequest{Entry: entry, ExpectedRevision: entry.Revision}); err != nil {
		t.Fatal(err)
	}
	runtime.tasks.mu.Lock()
	delete(runtime.tasks.tasks, started.Ref.TaskID) // simulate a process restart/cache loss
	runtime.tasks.mu.Unlock()
	runtime.tasks.registerSandboxRuntime(backend)

	snapshot, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: started.Ref.TaskID, Principal: session.ActorKindUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if handle.terminateCalls() != 1 || snapshot.Running || snapshot.State != taskapi.StateCompleted {
		t.Fatalf("Cancel() = %#v terminate=%d; want the confirmed exit after sending the claimed cancellation", snapshot, handle.terminateCalls())
	}
}

func TestCommandTaskWaitClaimTimeoutReturnsDurableState(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	persistErr := errors.New("forced terminal command persistence failure")
	store := &commandTerminalGateTaskStore{
		sagaTaskStore: newSagaTaskStore(),
		started:       make(chan struct{}),
		release:       make(chan struct{}),
		err:           persistErr,
	}
	runtime.tasks.store = store
	commandSession := newConcurrentCommandWaitSession()
	backend := newCommandStartProbe(commandSession, nil)
	runtime.tasks.registerSandboxRuntime(backend)
	started, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60",
		Workdir: activeSession.CWD,
		Yield:   0,
	})
	if err != nil {
		t.Fatal(err)
	}

	type taskControlResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	cancelDone := make(chan taskControlResult, 1)
	go func() {
		snapshot, cancelErr := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
			TaskID: started.Ref.TaskID, Principal: session.ActorKindController,
		})
		cancelDone <- taskControlResult{snapshot: snapshot, err: cancelErr}
	}()

	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent cancel did not reach terminal command persistence")
	}
	durable, err := store.Get(context.Background(), started.Ref.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if durable.State == taskapi.StateCancelled {
		t.Fatalf("durable state = %#v, want pre-terminal canonical state while Put is blocked", durable)
	}

	const yield = 100 * time.Millisecond
	waitStarted := time.Now()
	waited, err := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: started.Ref.TaskID, Yield: yield, Principal: session.ActorKindController,
	})
	elapsed := time.Since(waitStarted)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed < 50*time.Millisecond || elapsed >= time.Second {
		t.Fatalf("Task wait under durable claim contention elapsed = %v, want bounded near %v", elapsed, yield)
	}
	if waited.State != durable.State || waited.Running != durable.Running || waited.Revision != durable.Revision {
		t.Fatalf("Task wait snapshot = %#v, want durable canonical state %#v", waited, durable)
	}

	close(store.release)
	select {
	case cancelled := <-cancelDone:
		if !errors.Is(cancelled.err, persistErr) {
			t.Fatalf("concurrent cancel error = %v, want %v", cancelled.err, persistErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent cancel did not return after terminal persistence was released")
	}
}

func TestCommandTaskWaitPrefersConcurrentDurableTerminalOverWaitError(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	commandSession := newConcurrentCommandWaitSession()
	commandSession.waitErr = errors.New("transient sandbox wait failure")
	commandSession.waitErrorRelease = make(chan struct{})
	backend := newCommandStartProbe(commandSession, nil)
	runtime.tasks.registerSandboxRuntime(backend)
	started, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60",
		Workdir: activeSession.CWD,
		Yield:   0,
	})
	if err != nil {
		t.Fatal(err)
	}

	type taskControlResult struct {
		snapshot taskapi.Snapshot
		err      error
	}
	waitDone := make(chan taskControlResult, 1)
	go func() {
		snapshot, waitErr := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
			TaskID: started.Ref.TaskID, Yield: 5 * time.Second, Principal: session.ActorKindController,
		})
		waitDone <- taskControlResult{snapshot: snapshot, err: waitErr}
	}()
	select {
	case <-commandSession.waitStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("command Task wait did not begin lifecycle observation")
	}

	cancelled, err := runtime.tasks.Cancel(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: started.Ref.TaskID, Principal: session.ActorKindController,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Running || cancelled.State != taskapi.StateCancelled {
		t.Fatalf("concurrent cancel snapshot = %#v, want cancelled terminal", cancelled)
	}
	store.mu.Lock()
	putsAfterCancel := store.puts
	entryAfterCancel := taskapi.CloneEntry(store.entries[started.Ref.TaskID])
	store.mu.Unlock()
	if entryAfterCancel == nil || entryAfterCancel.State != taskapi.StateCancelled {
		t.Fatalf("durable command after cancel = %#v, want cancelled terminal", entryAfterCancel)
	}
	close(commandSession.waitErrorRelease)

	select {
	case waited := <-waitDone:
		if waited.err != nil {
			t.Fatalf("Task wait error = %v, want canonical terminal to suppress stale wait error", waited.err)
		}
		if waited.snapshot.Running || waited.snapshot.State != taskapi.StateCancelled {
			t.Fatalf("Task wait snapshot = %#v, want canonical cancelled terminal", waited.snapshot)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Task wait did not return the concurrently committed terminal state")
	}

	store.mu.Lock()
	puts := store.puts
	entry := taskapi.CloneEntry(store.entries[started.Ref.TaskID])
	store.mu.Unlock()
	if puts != putsAfterCancel || entry == nil || entry.Revision != entryAfterCancel.Revision {
		t.Fatalf(
			"durable command changed during wait: before puts %d entry %#v; after puts %d entry %#v",
			putsAfterCancel, entryAfterCancel, puts, entry,
		)
	}
}

func TestCommandTaskWaitRemovesRehydratedDurableTerminalFromLiveRegistry(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newSagaTaskStore()
	runtime.tasks.store = store
	running := false
	commandSession := &yieldProbeSandboxSession{statusRunning: &running}
	started, err := runtime.tasks.StartCommand(
		context.Background(),
		activeSession,
		activeSession.SessionRef,
		newCommandStartProbe(commandSession, nil),
		taskapi.CommandStartRequest{
			Command: "printf 'done'",
			Workdir: activeSession.CWD,
			Yield:   0,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if started.Running || started.State != taskapi.StateCompleted {
		t.Fatalf("started command = %#v, want completed", started)
	}
	runtime.tasks.mu.RLock()
	_, active := runtime.tasks.tasks[started.Ref.TaskID]
	runtime.tasks.mu.RUnlock()
	if active {
		t.Fatalf("terminal command %q remained live after initial finalization", started.Ref.TaskID)
	}

	waited, err := runtime.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: started.Ref.TaskID, Yield: time.Second, Principal: session.ActorKindController,
	})
	if err != nil {
		t.Fatal(err)
	}
	if waited.Running || waited.State != taskapi.StateCompleted {
		t.Fatalf("Task wait snapshot = %#v, want completed durable command", waited)
	}
	runtime.tasks.mu.RLock()
	_, active = runtime.tasks.tasks[started.Ref.TaskID]
	runtime.tasks.mu.RUnlock()
	if active {
		t.Fatalf("Task wait retained rehydrated terminal command %q in live registry", started.Ref.TaskID)
	}
}

func (s *failFromPutTaskStore) Put(ctx context.Context, req taskapi.PutRequest) (*taskapi.Entry, error) {
	s.mu.Lock()
	s.puts++
	put := s.puts
	s.mu.Unlock()
	if put >= s.failFrom {
		return nil, s.err
	}
	return s.sagaTaskStore.Put(ctx, req)
}

func TestStartCommandRetainsLiveHandleWhenInitialPersistenceAndTerminateFail(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	terminateErr := errors.New("forced terminate failure")
	fakeSession := &yieldProbeSandboxSession{terminateErr: terminateErr}
	fake := &yieldProbeSandboxRuntime{session: fakeSession}
	store := newSagaTaskStore()
	store.failOnPut = 3 // durable intent + effect claim succeed; running update fails.
	runtime.tasks.store = store

	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, fake, taskapi.CommandStartRequest{
		Command: "sleep 60",
		Workdir: activeSession.CWD,
		Yield:   0,
	})
	if !errors.Is(err, terminateErr) {
		t.Fatalf("StartCommand() error = %v, want terminate failure", err)
	}
	if snapshot.Ref.TaskID == "" || snapshot.State != taskapi.StateUnknownOutcome || snapshot.Running {
		t.Fatalf("StartCommand() snapshot = %#v, want retained terminal unknown-outcome task", snapshot)
	}
	runtime.tasks.mu.RLock()
	retained := runtime.tasks.tasks[snapshot.Ref.TaskID]
	runtime.tasks.mu.RUnlock()
	if retained == nil {
		t.Fatal("live command handle was removed after cleanup failure")
	}
}

func TestCommandEffectClaimSurvivesTripleFailureAndRestart(t *testing.T) {
	t.Parallel()
	base, activeSession := newTestSessionService(t, "command-effect-claim-restart")
	store := &failFromPutTaskStore{
		sagaTaskStore: newSagaTaskStore(), failFrom: 3,
		err: errors.New("forced command task persistence outage"),
	}
	first, err := New(Config{Sessions: base, AgentFactory: chat.Factory{}, TaskStore: store})
	if err != nil {
		t.Fatal(err)
	}
	terminateErr := errors.New("forced terminate failure")
	fakeSession := &yieldProbeSandboxSession{terminateErr: terminateErr}
	snapshot, err := first.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef,
		&yieldProbeSandboxRuntime{session: fakeSession}, taskapi.CommandStartRequest{Command: "sleep 60"})
	if !errors.Is(err, terminateErr) || snapshot.Ref.TaskID == "" {
		t.Fatalf("StartCommand() = %#v, %v; want reachable task id and terminate failure", snapshot, err)
	}

	restarted, err := New(Config{Sessions: base, AgentFactory: chat.Factory{}, TaskStore: store})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := restarted.tasks.Wait(context.Background(), activeSession.SessionRef, taskapi.ControlRequest{
		TaskID: snapshot.Ref.TaskID, Principal: session.ActorKindUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Ref.TaskID != snapshot.Ref.TaskID || recovered.State != taskapi.StateUnknownOutcome {
		t.Fatalf("recovered snapshot = %#v, want durable unknown outcome", recovered)
	}
}

func TestRuntimeCommandToolReportsInvalidWorkdir(t *testing.T) {
	t.Parallel()
	_, active, runtime := newRuntimeRunCommandToolTestHarness(t)
	backend, err := host.New(host.Config{CWD: active.CWD})
	if err != nil {
		t.Fatal(err)
	}
	base := mustRuntimeRunCommandTool(t, backend)
	// The directory name is user input and can look like a sandbox diagnostic.
	workdir := filepath.Join(active.CWD, "host execution requires approval")
	raw := mustJSONRaw(map[string]any{"command": "pwd", "workdir": workdir})
	result, err := (runtimeCommandTool{base: base, session: active, sessionRef: active.SessionRef, tasks: runtime.tasks}).Call(
		t.Context(), tool.Call{ID: "invalid-workdir", Name: "RunCommand", Input: raw},
	)
	if !tool.HasFailedReply(err) || !errorcode.Is(err, tool.ErrorCodeInvalidInput) {
		t.Fatalf("Call() error = %v, want an invalid-input reply", err)
	}
	structured, ok := result.Structured()
	if !ok {
		t.Fatalf("Call() result = %#v, want JSON error payload", result)
	}
	var payload map[string]any
	if err := json.Unmarshal(structured, &payload); err != nil {
		t.Fatal(err)
	}
	message, _ := payload["error"].(string)
	if payload["state"] != "failed" || payload["error_code"] != "invalid_input" || payload["system_hint"] != nil || !strings.Contains(message, "Command did not start.") {
		t.Fatalf("Call() payload = %#v", payload)
	}
	t.Log(message)
}

func TestRuntimeCommandToolReturnsUnknownTaskIDOnTripleFailure(t *testing.T) {
	t.Parallel()
	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := &failFromPutTaskStore{
		sagaTaskStore: newSagaTaskStore(), failFrom: 3,
		err: errors.New("forced command task persistence outage"),
	}
	runtime.tasks.store = store
	fake := &yieldProbeSandboxRuntime{session: &yieldProbeSandboxSession{terminateErr: errors.New("forced terminate failure")}}
	base := mustRuntimeRunCommandTool(t, fake)
	raw, _ := json.Marshal(map[string]any{"command": "sleep 60", "yield_time_ms": 0})
	result, err := (runtimeCommandTool{base: base, session: activeSession, sessionRef: activeSession.SessionRef, tasks: runtime.tasks}).Call(
		context.Background(), tool.Call{ID: "command-triple-failure", Name: "RunCommand", Input: raw},
	)
	if !tool.HasFailedReply(err) {
		t.Fatalf("Call() error = %v, want canonical error result", err)
	}
	structured, ok := result.Structured()
	if !ok {
		t.Fatalf("Call() result = %#v, want JSON error payload", result)
	}
	var payload map[string]any
	if err := json.Unmarshal(structured, &payload); err != nil {
		t.Fatal(err)
	}
	if handle, _ := payload["handle"].(string); strings.TrimSpace(handle) == "" {
		t.Fatalf("Call() payload = %#v, want recoverable handle", payload)
	}
}

func TestStartCommandDefersCompletedCommandResultPersistenceToAgentLoop(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	completed := false
	fakeSession := &yieldProbeSandboxSession{
		statusRunning: &completed,
		stdout:        "out\n",
		stderr:        "err\n",
		result: sandbox.CommandResult{
			Stdout:   "out\n",
			Stderr:   "err\n",
			ExitCode: 0,
		},
	}
	fake := &yieldProbeSandboxRuntime{session: fakeSession}
	taskStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = taskStore

	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, fake, taskapi.CommandStartRequest{
		Command: "echo out; echo err >&2",
		Workdir: activeSession.CWD,
		Yield:   0,
	})
	if err != nil {
		t.Fatalf("StartCommand() error = %v", err)
	}
	if got, _ := snapshot.Result["result"].(string); got != "out\nerr\n" {
		t.Fatalf("snapshot result = %q, want merged terminal summary", got)
	}

	entry, err := taskStore.Get(context.Background(), snapshot.Ref.TaskID)
	if err != nil {
		t.Fatalf("task store Get() error = %v", err)
	}
	if _, exists := entry.Result["result"]; exists {
		t.Fatalf("stored result unexpectedly contains pre-canonical command output: %#v", entry.Result)
	}
	if _, exists := entry.Result["stdout"]; exists {
		t.Fatalf("stored result unexpectedly contains stdout: %#v", entry.Result)
	}
	if _, exists := entry.Result["stderr"]; exists {
		t.Fatalf("stored result unexpectedly contains stderr: %#v", entry.Result)
	}
	if _, exists := entry.Metadata["output_cursor"]; exists {
		t.Fatalf("stored metadata unexpectedly contains pre-canonical output_cursor: %#v", entry.Metadata)
	}
	listed, err := taskStore.ListSession(context.Background(), activeSession.SessionRef)
	if err != nil {
		t.Fatalf("task store ListSession() error = %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed tasks = %d, want 1", len(listed))
	}
	if _, exists := listed[0].Result["stdout"]; exists {
		t.Fatalf("listed result unexpectedly contains stdout: %#v", listed[0].Result)
	}
	if _, exists := listed[0].Result["stderr"]; exists {
		t.Fatalf("listed result unexpectedly contains stderr: %#v", listed[0].Result)
	}
}

func TestTaskRuntimeSyncCanonicalToolResultPersistsCommandResult(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	completed := false
	fakeSession := &yieldProbeSandboxSession{
		statusRunning: &completed,
		stdout:        "raw full output\n",
		result: sandbox.CommandResult{
			Stdout:   "raw full output\n",
			ExitCode: 0,
		},
	}
	fake := newCommandStartProbe(fakeSession, nil)
	fake.output = []sandbox.OutputChunk{{
		Stream: "stdout",
		Text:   "raw full output\n",
		Cursor: int64(len([]byte("raw full output\n"))),
	}}
	taskStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = taskStore

	snapshot, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, fake, taskapi.CommandStartRequest{
		Command: "printf raw",
		Workdir: activeSession.CWD,
		Yield:   0,
	})
	if err != nil {
		t.Fatalf("StartCommand() error = %v", err)
	}
	canonicalText := "short\n"
	eventTime := time.Unix(123, 0).UTC()
	err = runtime.tasks.syncCanonicalToolResult(context.Background(), activeSession.SessionRef, &session.Event{
		Type: session.EventTypeToolResult,
		Time: eventTime,
		Meta: trustedTaskResultMeta(nil),
		Tool: &session.EventTool{
			Name:   "RunCommand",
			Status: "completed",
			Output: map[string]any{
				"task_id":     snapshot.Ref.TaskID,
				"target_kind": string(taskapi.KindCommand),
				"state":       string(taskapi.StateCompleted),
				"result":      canonicalText,
				"exit_code":   0,
			},
		},
	})
	if err != nil {
		t.Fatalf("syncCanonicalToolResult() error = %v", err)
	}

	entry, err := taskStore.Get(context.Background(), snapshot.Ref.TaskID)
	if err != nil {
		t.Fatalf("task store Get() error = %v", err)
	}
	if got, _ := entry.Result["result"].(string); got != canonicalText {
		t.Fatalf("stored result = %q, want canonical result", got)
	}
	if got, ok := taskInt64Value(entry.Metadata["output_cursor"]); !ok || got != int64(len([]byte(canonicalText))) {
		t.Fatalf("stored output_cursor = %#v ok=%v, want canonical result byte length", entry.Metadata["output_cursor"], ok)
	}
	if got, ok := taskInt64Value(entry.Metadata[commandStreamOutputCursorMeta]); !ok || got != int64(len([]byte("raw full output\n"))) {
		t.Fatalf("stored stream replay cursor = %#v ok=%v, want monotonic pre-canonical cursor", entry.Metadata[commandStreamOutputCursorMeta], ok)
	}
	if _, exists := entry.Metadata["output_start_cursor"]; exists {
		t.Fatalf("stored metadata unexpectedly contains observation-only output_start_cursor: %#v", entry.Metadata)
	}
	if _, exists := entry.Metadata["output_delta"]; exists {
		t.Fatalf("stored metadata unexpectedly contains observation-only output_delta: %#v", entry.Metadata)
	}
	if !entry.UpdatedAt.Equal(eventTime) {
		t.Fatalf("stored UpdatedAt = %v, want canonical event time %v", entry.UpdatedAt, eventTime)
	}

}

func TestTaskRuntimeSyncCanonicalToolResultPersistsBatchTaskResults(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	taskStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = taskStore
	for _, id := range []string{"task-a", "task-b", "task-error"} {
		state := taskapi.StateCompleted
		if id == "task-b" {
			state = taskapi.StateFailed
		}
		if err := taskStore.Upsert(context.Background(), &taskapi.Entry{
			TaskID:  id,
			Kind:    taskapi.KindCommand,
			Session: activeSession.SessionRef,
			State:   state,
			Result:  map[string]any{"state": string(state)},
			Terminal: sandbox.TerminalRef{
				Backend:    sandbox.BackendHost,
				SessionID:  id + "-session",
				TerminalID: id + "-terminal",
			},
		}); err != nil {
			t.Fatalf("Upsert(%s) error = %v", id, err)
		}
	}

	err := runtime.tasks.syncCanonicalToolResult(context.Background(), activeSession.SessionRef, &session.Event{
		Type: session.EventTypeToolResult,
		Meta: trustedTaskResultMeta(nil),
		Tool: &session.EventTool{
			Name:   "Task",
			Status: "completed",
			Output: map[string]any{
				"action": "wait",
				"count":  3,
				"tasks": []any{
					map[string]any{"task_id": "task-a", "target_kind": string(taskapi.KindCommand), "state": string(taskapi.StateCompleted), "result": "canonical a\n", "exit_code": 0},
					map[string]any{"task_id": "task-b", "target_kind": string(taskapi.KindCommand), "state": string(taskapi.StateFailed), "result": "canonical b\n", "exit_code": 1},
					map[string]any{"task_id": "task-error", "target_kind": string(taskapi.KindCommand), "error": "not updated"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("syncCanonicalToolResult(batch) error = %v", err)
	}

	for _, tc := range []struct {
		id     string
		result string
		state  taskapi.State
	}{
		{id: "task-a", result: "canonical a\n", state: taskapi.StateCompleted},
		{id: "task-b", result: "canonical b\n", state: taskapi.StateFailed},
	} {
		entry, err := taskStore.Get(context.Background(), tc.id)
		if err != nil {
			t.Fatalf("Get(%s) error = %v", tc.id, err)
		}
		if got, _ := entry.Result["result"].(string); got != tc.result {
			t.Fatalf("Get(%s) result = %q, want %q", tc.id, got, tc.result)
		}
		if entry.State != tc.state {
			t.Fatalf("Get(%s) state = %q, want %q", tc.id, entry.State, tc.state)
		}
	}
	entry, err := taskStore.Get(context.Background(), "task-error")
	if err != nil {
		t.Fatalf("Get(task-error) error = %v", err)
	}
	if _, exists := entry.Result["error"]; exists {
		t.Fatalf("batch item without state unexpectedly overwrote task-error: %#v", entry.Result)
	}
}

func TestTaskRuntimeIgnoresUntrustedToolResultForExistingTask(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newFileTaskStoreForTest(t)
	runtime.tasks.store = store
	entry := &taskapi.Entry{
		TaskID:  "task-protected",
		Handle:  "command-7",
		Kind:    taskapi.KindCommand,
		Session: activeSession.SessionRef,
		State:   taskapi.StateRunning,
		Running: true,
		Result:  map[string]any{"state": string(taskapi.StateRunning)},
	}
	if err := store.Upsert(context.Background(), entry); err != nil {
		t.Fatal(err)
	}

	err := runtime.tasks.syncCanonicalToolResult(context.Background(), activeSession.SessionRef, &session.Event{
		Type: session.EventTypeToolResult,
		Tool: &session.EventTool{
			ID:     "external-call",
			Name:   "RunCommand",
			Status: "completed",
			Output: map[string]any{
				"handle": "command-7", "target_kind": string(taskapi.KindCommand),
				"state": string(taskapi.StateCompleted), "result": "spoofed\n",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get(context.Background(), entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != taskapi.StateRunning || !stored.Running || taskStringValue(stored.Result["result"]) != "" {
		t.Fatalf("untrusted result changed Task entry: %#v", stored)
	}
}

func TestLookupCommandDoesNotBackfillExplicitlyUntrustedToolResult(t *testing.T) {
	t.Parallel()

	sessions, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	store := newFileTaskStoreForTest(t)
	runtime.tasks.store = store
	eventTime := time.Now().UTC()
	entry := &taskapi.Entry{
		TaskID:    "task-protected-backfill",
		Handle:    "command-7",
		Kind:      taskapi.KindCommand,
		Session:   activeSession.SessionRef,
		State:     taskapi.StateCompleted,
		CreatedAt: eventTime.Add(-2 * time.Minute),
		UpdatedAt: eventTime.Add(-time.Minute),
		Metadata:  map[string]any{"parent_call": "external-call"},
		Result: map[string]any{
			"state": string(taskapi.StateCompleted), "result": "producer result", "exit_code": 0,
		},
	}
	if err := store.Upsert(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.AppendEvent(context.Background(), session.AppendEventRequest{
		SessionRef: activeSession.SessionRef,
		Event: &session.Event{
			Type: session.EventTypeToolResult,
			Time: eventTime,
			Meta: taskResultMeta(nil, false),
			Tool: &session.EventTool{
				ID: "external-call", Name: "RunCommand", Status: "completed",
				Output: map[string]any{
					"handle": "command-7", "target_kind": string(taskapi.KindCommand),
					"parent_call": "external-call", "state": string(taskapi.StateCompleted),
					"result": "spoofed history\n", "exit_code": 0,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	command, err := runtime.tasks.lookupCommand(context.Background(), activeSession.SessionRef, entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskStringValue(command.result["result"]); got != "producer result" {
		t.Fatalf("lookup result = %q, want producer-owned result", got)
	}
	stored, err := store.Get(context.Background(), entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskStringValue(stored.Result["result"]); got != "producer result" {
		t.Fatalf("stored result = %q, want producer-owned result", got)
	}
}

func TestLookupCommandBackfillsCanonicalResultFromSessionHistory(t *testing.T) {
	t.Parallel()

	sessions, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	taskStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = taskStore
	entry := &taskapi.Entry{
		TaskID:  "task-backfill",
		Kind:    taskapi.KindCommand,
		Session: activeSession.SessionRef,
		State:   taskapi.StateCompleted,
		Metadata: map[string]any{
			"parent_call": "run-backfill",
		},
		Result: map[string]any{"state": string(taskapi.StateCompleted), "exit_code": 0},
		Terminal: sandbox.TerminalRef{
			Backend:    sandbox.BackendHost,
			SessionID:  "term-backfill-session",
			TerminalID: "term-backfill",
		},
	}
	if err := taskStore.Upsert(context.Background(), entry); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}
	if _, err := sessions.AppendEvent(context.Background(), session.AppendEventRequest{
		SessionRef: activeSession.SessionRef,
		Event: &session.Event{
			Type: session.EventTypeToolResult,
			Tool: &session.EventTool{
				ID:     "run-backfill",
				Name:   "RunCommand",
				Status: "completed",
				Output: map[string]any{
					"task_id":   "task-backfill",
					"state":     string(taskapi.StateCompleted),
					"result":    "canonical from history\n",
					"exit_code": 0,
				},
			},
		},
	}); err != nil {
		t.Fatalf("AppendEvent(tool result) error = %v", err)
	}

	task, err := runtime.tasks.lookupCommand(context.Background(), activeSession.SessionRef, "task-backfill")
	if err != nil {
		t.Fatalf("lookupCommand() error = %v", err)
	}
	if got, _ := task.result["result"].(string); got != "canonical from history\n" {
		t.Fatalf("rehydrated task result = %q, want canonical history result", got)
	}
	stored, err := taskStore.Get(context.Background(), "task-backfill")
	if err != nil {
		t.Fatalf("Get(after backfill) error = %v", err)
	}
	if got, _ := stored.Result["result"].(string); got != "canonical from history\n" {
		t.Fatalf("stored result after backfill = %q, want canonical history result", got)
	}
}

func TestTaskStreamBackfillDefersToActiveSessionFenceOwner(t *testing.T) {
	t.Parallel()

	sessions, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	baseStore := newFileTaskStoreForTest(t)
	eventTime := time.Now().UTC()
	stale := &taskapi.Entry{
		TaskID:    "task-fence-contended-backfill",
		Handle:    "command-7",
		Kind:      taskapi.KindCommand,
		Session:   activeSession.SessionRef,
		State:     taskapi.StateCompleted,
		CreatedAt: eventTime.Add(-2 * time.Minute),
		UpdatedAt: eventTime.Add(-time.Minute),
		Result: map[string]any{
			"state":     string(taskapi.StateCompleted),
			"exit_code": 0,
		},
		Metadata: map[string]any{"parent_call": "run-fence-contended"},
	}
	if err := baseStore.Upsert(context.Background(), stale); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}
	stored, err := baseStore.Get(context.Background(), stale.TaskID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	authoritative := taskapi.CloneEntry(stored)
	authoritative.Revision++
	authoritative.UpdatedAt = eventTime.Add(time.Minute)
	authoritative.Result = map[string]any{
		"state":     string(taskapi.StateCompleted),
		"result":    "producer-owned result\n",
		"exit_code": 0,
	}
	store := &fenceContendedBackfillTaskStore{
		Store:         baseStore,
		authoritative: authoritative,
	}
	runtime.tasks.store = store
	if _, err := sessions.AppendEvent(context.Background(), session.AppendEventRequest{
		SessionRef: activeSession.SessionRef,
		Event: &session.Event{
			Type: session.EventTypeToolResult,
			Time: eventTime,
			Tool: &session.EventTool{
				ID:     "run-fence-contended",
				Name:   "RunCommand",
				Status: "completed",
				Output: map[string]any{
					"handle":    stale.Handle,
					"state":     string(taskapi.StateCompleted),
					"result":    "history result\n",
					"exit_code": 0,
				},
			},
		},
	}); err != nil {
		t.Fatalf("AppendEvent(tool result) error = %v", err)
	}

	snapshot, err := runtime.tasks.lookupCommandCanonical(context.Background(), activeSession.SessionRef, stale.TaskID)
	if err != nil {
		t.Fatalf("canonical command reload error = %v", err)
	}
	if snapshot == nil || taskRawStringValue(snapshot.result["result"]) != "producer-owned result\n" {
		t.Fatalf("canonical command = %#v, want producer-owned result", snapshot)
	}
	if calls := store.calls(); calls != 1 {
		t.Fatalf("backfill Put calls = %d, want one fenced attempt without retry", calls)
	}
}

func TestTaskControlWriteFailsClosedWhenReloadLosesSessionFence(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	baseStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = baseStore
	running := true
	sessionProbe := &commandWriteProbeSession{
		yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running},
	}
	started, err := runtime.tasks.StartCommand(t.Context(), activeSession, activeSession.SessionRef, newCommandStartProbe(sessionProbe, nil), taskapi.CommandStartRequest{
		Command: "controlled stdin", Workdir: activeSession.CWD, Yield: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.tasks.store = commandReloadErrorTaskStore{Store: baseStore, err: &session.FenceConflictError{SessionID: activeSession.SessionID, Detail: "owner was lost"}}
	request := taskapi.ControlRequest{TaskID: started.Ref.TaskID, Input: "input", Principal: session.ActorKindTool}
	_, err = runtime.tasks.Write(t.Context(), activeSession.SessionRef, request)
	if !errors.Is(err, session.ErrFenceConflict) {
		t.Fatalf("Task Write() error = %v, want Session fence conflict", err)
	}
	if calls := sessionProbe.writeCalls(); calls != 0 {
		t.Fatalf("sandbox WriteInput calls = %d, want none after Session fence loss", calls)
	}
	// The same producer accepts stdin once the authoritative read succeeds.
	runtime.tasks.store = baseStore
	if _, err := runtime.tasks.Write(t.Context(), activeSession.SessionRef, request); err != nil {
		t.Fatal(err)
	}
	if calls := sessionProbe.writeCalls(); calls != 1 {
		t.Fatalf("sandbox WriteInput calls = %d, want one after successful reload", calls)
	}
}

type commandReloadErrorTaskStore struct {
	taskapi.Store
	err error
}

func (s commandReloadErrorTaskStore) Get(context.Context, string) (*taskapi.Entry, error) {
	return nil, s.err
}

func TestLookupCommandCanonicalDoesNotRegressNewerDurableUnknownOutcome(t *testing.T) {
	t.Parallel()

	sessions, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	taskStore := newFileTaskStoreForTest(t)
	runtime.tasks.store = taskStore
	durableTime := time.Now().Add(time.Hour)
	entry := &taskapi.Entry{
		TaskID: "task-monotonic-backfill", Kind: taskapi.KindCommand, Session: activeSession.SessionRef,
		State: taskapi.StateUnknownOutcome, Running: true, UpdatedAt: durableTime,
		Spec:     map[string]any{"command": "sleep 60"},
		Result:   map[string]any{"state": string(taskapi.StateUnknownOutcome)},
		Metadata: map[string]any{"command_phase": commandPhaseEffectClaimed},
	}
	if err := taskStore.Upsert(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	storedBefore, err := taskStore.Get(context.Background(), entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.AppendEvent(context.Background(), session.AppendEventRequest{
		SessionRef: activeSession.SessionRef,
		Event: &session.Event{Type: session.EventTypeToolResult, Time: durableTime.Add(time.Hour), Tool: &session.EventTool{
			Name: "RunCommand", Status: "completed", Output: map[string]any{
				"task_id": entry.TaskID, "state": string(taskapi.StateCompleted), "result": "historical result",
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	task, err := runtime.tasks.lookupCommandCanonical(context.Background(), activeSession.SessionRef, entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.state != taskapi.StateUnknownOutcome || task.running {
		t.Fatalf("canonical task state/running = %q/%v, want terminal durable unknown", task.state, task.running)
	}
	storedAfter, err := taskStore.Get(context.Background(), entry.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if storedAfter.Revision != storedBefore.Revision || storedAfter.State != taskapi.StateUnknownOutcome {
		t.Fatalf("durable entry regressed: before=%#v after=%#v", storedBefore, storedAfter)
	}
}

func TestCommandStartRequiresCASStoreBeforeExternalEffect(t *testing.T) {
	t.Parallel()

	_, activeSession, runtime := newRuntimeRunCommandToolTestHarness(t)
	runtime.tasks.store = &upsertOnlySagaStore{base: newSagaTaskStore()}
	running := true
	handle := &commandTerminateProbeSession{yieldProbeSandboxSession: &yieldProbeSandboxSession{statusRunning: &running}}
	backend := newCommandStartProbe(handle, nil)
	_, err := runtime.tasks.StartCommand(context.Background(), activeSession, activeSession.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "sleep 60", ParentCall: "cas-required",
	})
	if err == nil || !strings.Contains(err.Error(), "CASStore") || backend.startCalls() != 0 {
		t.Fatalf("StartCommand() error/start calls = %v/%d, want fail closed before Start", err, backend.startCalls())
	}
}

func TestNormalizeTaskControlRequestPreservesAppendNewline(t *testing.T) {
	t.Parallel()
	exact := false
	normalized := normalizeTaskControlRequest(taskapi.ControlRequest{AppendNewline: &exact})
	if normalized.AppendNewline == nil || *normalized.AppendNewline {
		t.Fatalf("AppendNewline = %#v, want false", normalized.AppendNewline)
	}
	exact = true
	if *normalized.AppendNewline {
		t.Fatal("AppendNewline aliases caller pointer, want isolated clone")
	}
}

func TestNormalizeTaskWriteInputUsesTerminalLineEndingAndExactMode(t *testing.T) {
	t.Parallel()
	exact := false
	appendLine := true
	for _, test := range []struct {
		name          string
		input         string
		appendNewline *bool
		backend       sandbox.Backend
		want          string
	}{
		{name: "unix default line", input: "demo", backend: sandbox.BackendSeatbelt, want: "demo\n"},
		{name: "unix explicit line", input: "demo", appendNewline: &appendLine, backend: sandbox.BackendBwrap, want: "demo\n"},
		{name: "windows default line", input: "demo", backend: sandbox.BackendWindows, want: "demo\r"},
		{name: "windows MXC default line", input: "demo", backend: sandbox.BackendWindowsMXC, want: "demo\r"},
		{name: "windows MXC exact line feed", input: "demo\n", appendNewline: &exact, backend: sandbox.BackendWindowsMXC, want: "demo\n"},
		{name: "windows replaces line feed", input: "demo\n", backend: sandbox.BackendWindows, want: "demo\r"},
		{name: "windows collapses crlf", input: "demo\r\n", backend: sandbox.BackendWindows, want: "demo\r"},
		{name: "already terminated", input: "demo\r", backend: sandbox.BackendWindows, want: "demo\r"},
		{name: "exact escape", input: "\x1b[A", appendNewline: &exact, backend: sandbox.BackendWindows, want: "\x1b[A"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := normalizeTaskWriteInput(test.input, test.appendNewline, test.backend); got != test.want {
				t.Fatalf("normalizeTaskWriteInput() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCommandTaskSuccessfulDiagnosticTextIsOnlyOutput(t *testing.T) {
	t.Parallel()
	const text = "DecodePermissionRequest\nexample: GOCACHE: read-only file system\n"
	_, active, runtime := newRuntimeRunCommandToolTestHarness(t)
	running := false
	handle := &yieldProbeSandboxSession{
		statusRunning: &running,
		stdout:        text,
		result: sandbox.CommandResult{
			Stdout: text, ExitCode: 0, Route: sandbox.RouteSandbox, Backend: sandbox.BackendSeatbelt,
		},
	}
	backend := newCommandStartProbe(handle, nil)
	snapshot, err := runtime.tasks.StartCommand(t.Context(), active, active.SessionRef, backend, taskapi.CommandStartRequest{
		Command: "cat diagnostics.txt", Workdir: active.CWD, ParentCall: "quoted-diagnostics",
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != taskapi.StateCompleted {
		t.Fatalf("state = %s, want completed", snapshot.State)
	}
	for _, key := range []string{"error", "error_code", "system_hint"} {
		if value, exists := snapshot.Result[key]; exists {
			t.Fatalf("quoted diagnostics produced %s = %#v", key, value)
		}
	}
	if got, _ := snapshot.Result["result"].(string); !strings.Contains(got, text) {
		t.Fatalf("output lost quoted diagnostics: %q", got)
	}
}

func TestCommandHandleLookupDuringApprovalRefresh(t *testing.T) {
	t.Parallel()
	ref := session.SessionRef{SessionID: "identity-session"}
	command := &commandTask{sessionRef: ref, handle: "command", state: taskapi.StateWaitingApproval, running: true}
	tasks := &taskRuntime{tasks: map[string]*commandTask{"command-id": command}}
	entry := &taskapi.Entry{TaskID: "command-id", Session: ref, Handle: "command", State: taskapi.StateWaitingApproval, Running: true}
	var group sync.WaitGroup
	group.Go(func() {
		for range 2000 {
			applyCommandEntry(command, entry)
		}
	})
	group.Go(func() {
		for range 2000 {
			identity, err := tasks.resolveTaskHandle(t.Context(), ref, "command")
			if err != nil || identity.taskID != "command-id" {
				t.Errorf("wrong original identity %+v %v", identity, err)
				return
			}
		}
	})
	group.Wait()
}
