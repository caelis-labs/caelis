package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/consoleoutput"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/executil"
)

const hostTerminateDrain = 500 * time.Millisecond

// Config defines one host-backed sandbox runtime.
type Config struct {
	CWD       string
	Execution *sandbox.ExecutionConfig
	BaseEnv   []string
}

// Runtime is the minimal host-backed sandbox runtime implementation.
type Runtime struct {
	fs        hostFS
	env       sandbox.EnvironmentSnapshot
	execution *sandbox.ExecutionConfig

	mu       sync.RWMutex
	sessions map[string]*hostSession
	status   sandbox.Status
}

// New returns one host-backed sandbox runtime.
func New(cfg Config) (*Runtime, error) {
	if err := sandbox.ValidateExecutionConfig(cfg.Execution); err != nil {
		return nil, err
	}
	cwd := cfg.CWD
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	return &Runtime{
		fs:        hostFS{cwd: cwd},
		env:       sandbox.NewEnvironmentSnapshot(cfg.Execution, cfg.BaseEnv),
		execution: sandbox.CloneExecutionConfig(cfg.Execution),
		sessions:  map[string]*hostSession{},
		status: sandbox.Status{
			RequestedBackend: sandbox.BackendHost,
			ResolvedBackend:  sandbox.BackendHost,
		},
	}, nil
}

func (r *Runtime) FileSystem() sandbox.FileSystem {
	return r.fs
}

func (r *Runtime) FileSystemFor(_ sandbox.Constraints) sandbox.FileSystem {
	return r.fs
}

func (r *Runtime) Describe() sandbox.Descriptor {
	return sandbox.Descriptor{
		Backend:   sandbox.BackendHost,
		Isolation: sandbox.IsolationHost,
		Capabilities: sandbox.CapabilitySet{
			FileSystem:     true,
			CommandExec:    true,
			AsyncSessions:  true,
			TTY:            hostTTYSupported(),
			NetworkControl: false,
			PathPolicy:     false,
			EnvPolicy:      true,
		},
		DefaultConstraints: sandbox.Constraints{
			Route:      sandbox.RouteHost,
			Backend:    sandbox.BackendHost,
			Permission: sandbox.PermissionFullAccess,
			Isolation:  sandbox.IsolationHost,
			Network:    sandbox.NetworkInherit,
		},
	}
}

func (r *Runtime) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	req = sandbox.CloneRequest(req)
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return sandbox.CommandResult{}, err
	}
	if req.TTY {
		session, err := r.Start(ctx, req)
		if err != nil {
			return sandbox.CommandResult{Route: sandbox.RouteHost, Backend: sandbox.BackendHost}, err
		}
		return executil.WaitSession(ctx, session, req.Stdin)
	}
	dir := sandbox.CommandDirectory(r.fs.cwd, req.Dir)
	if err := executil.ValidateCommandWorkDir(dir); err != nil {
		return sandbox.CommandResult{Route: sandbox.RouteHost, Backend: sandbox.BackendHost}, err
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	cmd := newShellCommand(runCtx, req.Command, len(req.Stdin) > 0, r.execution, r.fs.cwd, dir)
	cmd.Dir = dir
	cmd.Env = r.env.ForCommand(req)
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	stdout := newCappedOutputBuffer(hostOutputCap)
	stderr := newCappedOutputBuffer(hostOutputCap)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()

	result := sandbox.CommandResult{
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
		Route:   sandbox.RouteHost,
		Backend: sandbox.BackendHost,
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if req.OnOutput != nil {
		if result.Stdout != "" {
			req.OnOutput(sandbox.OutputChunk{Stream: "stdout", Text: result.Stdout, Cursor: int64(len([]byte(result.Stdout)))})
		}
		if result.Stderr != "" {
			req.OnOutput(sandbox.OutputChunk{Stream: "stderr", Text: result.Stderr, Cursor: int64(len([]byte(result.Stderr)))})
		}
	}
	return result, executil.CommandWorkDirStartError(dir, err)
}

func (r *Runtime) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req = sandbox.CloneRequest(req)
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return nil, err
	}
	if req.TTY && !hostTTYSupported() {
		return nil, errors.New("impl/sandbox/host: async tty is not supported")
	}
	dir := sandbox.CommandDirectory(r.fs.cwd, req.Dir)
	if err := executil.ValidateCommandWorkDir(dir); err != nil {
		return nil, err
	}
	sessionID, err := newID("exec")
	if err != nil {
		return nil, err
	}
	terminalID, err := newID("term")
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cmd := newShellCommand(context.WithoutCancel(ctx), req.Command, req.TTY, r.execution, r.fs.cwd, dir)
	cmd.Dir = dir
	cmd.Env = r.env.ForCommand(req)
	proc, err := startHostProcess(cmd, req.TTY)
	if err != nil {
		return nil, executil.CommandWorkDirStartError(dir, err)
	}
	session := &hostSession{
		ref: sandbox.SessionRef{
			Backend:   sandbox.BackendHost,
			SessionID: sessionID,
		},
		terminal: sandbox.TerminalRef{
			Backend:    sandbox.BackendHost,
			SessionID:  sessionID,
			TerminalID: terminalID,
		},
		process:       proc,
		running:       true,
		supportsInput: req.TTY,
		startedAt:     now,
		updatedAt:     now,
		done:          make(chan struct{}),
		onOutput:      req.OnOutput,
		outputSignal:  make(chan struct{}),
	}
	if req.Timeout > 0 {
		session.timer = time.AfterFunc(time.Until(now.Add(req.Timeout)), func() {
			_ = session.stop(context.DeadlineExceeded)
		})
	}
	r.mu.Lock()
	r.sessions[sessionID] = session
	r.mu.Unlock()

	session.wg.Add(1)
	go session.readStream(proc.stdout, "stdout")
	if proc.stderr != nil {
		session.wg.Add(1)
		go session.readStream(proc.stderr, "stderr")
	}
	go session.waitForExit()
	return session, nil
}

func (r *Runtime) OpenSession(id string) (sandbox.Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	session, ok := r.sessions[strings.TrimSpace(id)]
	if !ok {
		return nil, fmt.Errorf("impl/sandbox/host: session %q not found", id)
	}
	return session, nil
}

func (r *Runtime) OpenSessionRef(ref sandbox.SessionRef) (sandbox.Session, error) {
	ref = sandbox.CloneSessionRef(ref)
	if ref.Backend != "" && ref.Backend != sandbox.BackendHost {
		return nil, fmt.Errorf("impl/sandbox/host: backend %q is unsupported", ref.Backend)
	}
	return r.OpenSession(ref.SessionID)
}

func (r *Runtime) SupportedBackends() []sandbox.Backend {
	return []sandbox.Backend{sandbox.BackendHost}
}

func (r *Runtime) Status() sandbox.Status {
	return sandbox.CloneStatus(r.status)
}

func (r *Runtime) Close() error {
	r.mu.RLock()
	sessions := make([]*hostSession, 0, len(r.sessions))
	for _, session := range r.sessions {
		sessions = append(sessions, session)
	}
	r.mu.RUnlock()
	for _, session := range sessions {
		_ = session.Terminate(context.Background())
	}
	return nil
}

type hostSession struct {
	ref      sandbox.SessionRef
	terminal sandbox.TerminalRef

	process hostProcess
	timer   *time.Timer
	done    chan struct{}
	wg      sync.WaitGroup

	onOutput func(sandbox.OutputChunk)

	mu            sync.RWMutex
	stdout        []byte
	stderr        []byte
	stdoutTotal   int64
	stderrTotal   int64
	stdoutText    hostOutputDecoder
	stderrText    hostOutputDecoder
	outputSignal  chan struct{}
	stdoutCursor  int64
	stderrCursor  int64
	running       bool
	supportsInput bool
	exitCode      int
	waitErr       error
	outcome       sandbox.SessionOutcome
	rootExited    bool
	stopCause     error
	callbacks     int
	startedAt     time.Time
	updatedAt     time.Time
}

// The root receipt precedes descendant cleanup and EOF. Only waitForExit
// owns those steps; observers and cancellation never close the output pipes.
type hostProcess struct {
	stdin          io.WriteCloser
	stdout, stderr io.ReadCloser
	wait           func() (int, error)
	terminate      func() error
	drain          func() error
}

func (s *hostSession) Ref() sandbox.SessionRef {
	return sandbox.CloneSessionRef(s.ref)
}

func (s *hostSession) Terminal() sandbox.TerminalRef {
	return sandbox.CloneTerminalRef(s.terminal)
}

func (s *hostSession) WriteInput(_ context.Context, input []byte) error {
	s.mu.RLock()
	writer := s.process.stdin
	running := s.running && !s.rootExited
	s.mu.RUnlock()
	if !running {
		return fmt.Errorf("impl/sandbox/host: session %q is not running", s.ref.SessionID)
	}
	if writer == nil {
		return fmt.Errorf("impl/sandbox/host: session %q does not accept stdin", s.ref.SessionID)
	}
	if len(input) == 0 {
		return nil
	}
	_, err := writer.Write(input)
	return err
}

func (s *hostSession) ReadOutput(_ context.Context, stdoutMarker, stderrMarker int64) (stdout, stderr []byte, newStdoutMarker, newStderrMarker int64, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if stdoutMarker < 0 {
		stdoutMarker = 0
	}
	if stderrMarker < 0 {
		stderrMarker = 0
	}
	stdout, newStdoutMarker = consoleoutput.CappedOutputSince(s.stdout, s.stdoutTotal, stdoutMarker)
	stderr, newStderrMarker = consoleoutput.CappedOutputSince(s.stderr, s.stderrTotal, stderrMarker)
	return stdout, stderr, newStdoutMarker, newStderrMarker, nil
}

func (s *hostSession) AwaitOutput(ctx context.Context, cursor sandbox.OutputCursor) (sandbox.OutputObservation, error) {
	observation, err := executil.AwaitOutput(ctx, cursor, func() executil.OutputSnapshot[sandbox.SessionStatus] {
		s.mu.RLock()
		defer s.mu.RUnlock()
		status := s.statusLocked()
		return executil.OutputSnapshot[sandbox.SessionStatus]{
			Signal:    s.outputSignal,
			Published: sandbox.OutputCursor{Stdout: s.stdoutCursor, Stderr: s.stderrCursor},
			Available: sandbox.OutputCursor{Stdout: s.stdoutTotal, Stderr: s.stderrTotal},
			Terminal:  !status.Running,
			Status:    status,
		}
	})
	if err != nil {
		return sandbox.OutputObservation{}, err
	}
	return sandbox.CloneOutputObservation(sandbox.OutputObservation{
		Cursor: observation.Cursor,
		Status: observation.Status,
	}), nil
}

func (s *hostSession) Status(_ context.Context) (sandbox.SessionStatus, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sandbox.CloneSessionStatus(s.statusLocked()), nil
}

func (s *hostSession) statusLocked() sandbox.SessionStatus {
	return sandbox.SessionStatus{
		SessionRef:    s.ref,
		Terminal:      s.terminal,
		Running:       s.running,
		SupportsInput: s.supportsInput && !s.rootExited && s.running,
		Outcome:       s.outcome,
		ExitCode:      s.exitCode,
		StartedAt:     s.startedAt,
		UpdatedAt:     s.updatedAt,
	}
}

func (s *hostSession) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout <= 0 {
		return s.Status(ctx)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return sandbox.SessionStatus{}, ctx.Err()
	case <-s.done:
		return s.Status(ctx)
	case <-timer.C:
		return s.Status(ctx)
	}
}

func (s *hostSession) Result(_ context.Context) (sandbox.CommandResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := sandbox.CommandResult{
		Stdout:   string(s.stdout),
		Stderr:   string(s.stderr),
		ExitCode: s.exitCode,
		Route:    sandbox.RouteHost,
		Backend:  s.ref.Backend,
	}
	if s.running {
		return result, fmt.Errorf("impl/sandbox/host: session %q is still running", s.ref.SessionID)
	}
	return result, s.waitErr
}

func (s *hostSession) stop(cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.rootExited || s.stopCause != nil {
		return nil
	}
	if err := s.process.terminate(); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return errorcode.Wrap(errorcode.UnknownOutcome, "", fmt.Errorf("impl/sandbox/host: terminate session %q: %w", s.ref.SessionID, err))
	}
	s.stopCause = cause
	return nil
}

func (s *hostSession) Terminate(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := s.stop(context.Canceled)
	s.mu.RLock()
	settled, inCallback := !s.running, s.callbacks > 0
	s.mu.RUnlock()
	if settled {
		return nil
	}
	if inCallback {
		return err
	}
	timer := time.NewTimer(hostTerminateDrain)
	defer timer.Stop()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	case <-timer.C:
		if err != nil {
			return err
		}
		return fmt.Errorf("impl/sandbox/host: session %q: %w", s.ref.SessionID, sandbox.ErrSessionExitPending)
	}
}

func (s *hostSession) readStream(reader io.Reader, stream string) {
	defer s.wg.Done()
	if closer, ok := reader.(io.Closer); ok {
		defer closer.Close()
	}
	buf := make([]byte, 8192)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			var decoded consoleoutput.StreamChunk
			switch stream {
			case "stderr":
				decoded = s.stderrText.Decode(chunk)
				s.stderr = consoleoutput.AppendCappedBytes(s.stderr, decoded.Stored, hostOutputCap)
				s.stderrTotal += int64(len(decoded.Stored))
			default:
				decoded = s.stdoutText.Decode(chunk)
				s.stdout = consoleoutput.AppendCappedBytes(s.stdout, decoded.Stored, hostOutputCap)
				s.stdoutTotal += int64(len(decoded.Stored))
			}
			s.updatedAt = time.Now()
			cursor := s.stdoutTotal
			committedCursor := s.stdoutText.committedCursor(s.stdoutTotal)
			if stream == "stderr" {
				cursor = s.stderrTotal
				committedCursor = s.stderrText.committedCursor(s.stderrTotal)
			}
			s.mu.Unlock()
			if s.onOutput != nil && len(decoded.Emit) > 0 {
				s.emitOutput(sandbox.OutputChunk{Stream: stream, Text: string(decoded.Emit), Cursor: committedCursor})
			}
			s.publishOutput(stream, cursor)
		}
		if err != nil {
			return
		}
	}
}

func (s *hostSession) waitForExit() {
	exitCode, err := s.process.wait()
	s.mu.Lock()
	s.rootExited = true
	cause := s.stopCause
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()

	// A successful stop request alone is not proof it won the exit race.
	// Preserve natural exits, including failures, even during a slow drain.
	var outcome sandbox.SessionOutcome
	switch {
	case cause != nil && hostKilled(exitCode, err):
		exitCode, err = -1, cause
		outcome = sandbox.SessionOutcomeCancelled
		if errors.Is(cause, context.DeadlineExceeded) {
			outcome = sandbox.SessionOutcomeFailed
		}
	case exitCode < 0 && !sandbox.IsCommandExit(err):
		outcome = sandbox.SessionOutcomeUnknown
		err = fmt.Errorf("impl/sandbox/host: session %q exit unavailable: %w", s.ref.SessionID, err)
	case exitCode < 0:
		outcome = sandbox.SessionOutcomeFailed
	case exitCode != 0:
		err = sandbox.MarkCommandExit(err)
	}
	if drainErr := s.process.drain(); drainErr != nil {
		outcome = sandbox.SessionOutcomeUnknown
		err = errors.Join(err, fmt.Errorf("impl/sandbox/host: session %q cleanup: %w", s.ref.SessionID, drainErr))
	}
	if outcome == sandbox.SessionOutcomeUnknown {
		err = errorcode.Wrap(errorcode.UnknownOutcome, "", err)
	}
	s.wg.Wait()

	s.mu.Lock()
	stdoutTail := s.stdoutText.Flush()
	stderrTail := s.stderrText.Flush()
	if len(stdoutTail.Stored) > 0 {
		s.stdout = consoleoutput.AppendCappedBytes(s.stdout, stdoutTail.Stored, hostOutputCap)
		s.stdoutTotal += int64(len(stdoutTail.Stored))
	}
	if len(stderrTail.Stored) > 0 {
		s.stderr = consoleoutput.AppendCappedBytes(s.stderr, stderrTail.Stored, hostOutputCap)
		s.stderrTotal += int64(len(stderrTail.Stored))
	}
	stdoutCursor := s.stdoutTotal
	stderrCursor := s.stderrTotal
	s.process = hostProcess{}
	s.mu.Unlock()
	if s.onOutput != nil {
		if len(stdoutTail.Emit) > 0 {
			s.emitOutput(sandbox.OutputChunk{Stream: "stdout", Text: string(stdoutTail.Emit), Cursor: stdoutCursor})
		}
		if len(stderrTail.Emit) > 0 {
			s.emitOutput(sandbox.OutputChunk{Stream: "stderr", Text: string(stderrTail.Emit), Cursor: stderrCursor})
		}
	}
	s.mu.Lock()
	s.stdoutCursor = stdoutCursor
	s.stderrCursor = stderrCursor
	s.exitCode, s.outcome, s.waitErr = exitCode, outcome, err
	s.running = false
	s.onOutput = nil
	s.updatedAt = time.Now()
	close(s.done)
	s.notifyOutputLocked()
	s.mu.Unlock()
}

func (s *hostSession) emitOutput(chunk sandbox.OutputChunk) {
	s.mu.Lock()
	s.callbacks++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.callbacks--
		s.mu.Unlock()
	}()
	s.onOutput(chunk)
}

func (s *hostSession) publishOutput(stream string, cursor int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch stream {
	case "stderr":
		if cursor <= s.stderrCursor {
			return
		}
		s.stderrCursor = cursor
	default:
		if cursor <= s.stdoutCursor {
			return
		}
		s.stdoutCursor = cursor
	}
	s.notifyOutputLocked()
}

func (s *hostSession) notifyOutputLocked() {
	if s.outputSignal != nil {
		close(s.outputSignal)
	}
	s.outputSignal = make(chan struct{})
}

type hostFS struct {
	cwd string
}

func (h hostFS) Getwd() (string, error) { return h.cwd, nil }

func (h hostFS) UserHomeDir() (string, error) { return os.UserHomeDir() }

func (h hostFS) Open(path string) (*os.File, error) {
	return openRegularFile(path)
}

// OpenRoot lets policyfs anchor operations on physical paths without
// assuming that an arbitrary sandbox.FileSystem uses the native filesystem.
func (h hostFS) OpenRoot(path string) (*os.Root, error) { return os.OpenRoot(path) }

func (h hostFS) ReadDir(path string) ([]os.DirEntry, error) { return os.ReadDir(path) }

func (h hostFS) Stat(path string) (os.FileInfo, error) { return os.Stat(path) }

func (h hostFS) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

func (h hostFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	return os.WriteFile(path, data, perm)
}

func (h hostFS) MkdirAll(path string, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o755
	}
	return os.MkdirAll(path, perm)
}

func (h hostFS) Glob(pattern string) ([]string, error) { return filepath.Glob(pattern) }

func (h hostFS) WalkDir(root string, fn fs.WalkDirFunc) error { return filepath.WalkDir(root, fn) }

const hostOutputCap = 1024 * 1024

var _ sandbox.Runtime = (*Runtime)(nil)
var _ sandbox.Session = (*hostSession)(nil)

type factory struct{}

func (factory) Backend() sandbox.Backend { return sandbox.BackendHost }

func (factory) Build(cfg sandbox.Config) (sandbox.Runtime, error) {
	return New(Config{CWD: cfg.CWD, Execution: cfg.Execution, BaseEnv: cfg.BaseEnv})
}

func init() {
	sandbox.RegisterBuiltInBackendFactory(factory{})
}

func newID(prefix string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}
