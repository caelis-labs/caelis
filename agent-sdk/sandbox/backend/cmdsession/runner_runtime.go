package cmdsession

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policyfs"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/executil"
)

// Runner executes commands for a backend and manages its asynchronous sessions.
type Runner interface {
	Run(context.Context, sandbox.CommandRequest) (sandbox.CommandResult, error)
	StartAsync(context.Context, sandbox.CommandRequest) (string, error)
	WriteInput(sessionID string, input []byte) error
	ReadOutput(sessionID string, stdoutMarker, stderrMarker int64) (stdout, stderr []byte, newStdoutMarker, newStderrMarker int64, err error)
	AwaitOutput(context.Context, string, sandbox.OutputCursor) (OutputObservation, error)
	GetSessionStatus(sessionID string) (SessionStatus, error)
	WaitSession(context.Context, string, time.Duration) (sandbox.CommandResult, error)
	TerminateSession(sessionID string) error
	Close() error
}

type RuntimeConfig struct {
	CWD        string
	Backend    sandbox.Backend
	Descriptor sandbox.Descriptor
	Status     sandbox.Status
	BaseFS     sandbox.FileSystem
	Policy     func(sandbox.Constraints) policy.Policy
	Runner     Runner
}

type Runtime struct {
	cwd        string
	backend    sandbox.Backend
	descriptor sandbox.Descriptor
	status     sandbox.Status
	baseFS     sandbox.FileSystem
	policy     func(sandbox.Constraints) policy.Policy
	runner     Runner
}

func NewRuntime(cfg RuntimeConfig) *Runtime {
	return &Runtime{
		cwd:        cfg.CWD,
		backend:    cfg.Backend,
		descriptor: sandbox.CloneDescriptor(cfg.Descriptor),
		status:     sandbox.CloneStatus(cfg.Status),
		baseFS:     cfg.BaseFS,
		policy:     cfg.Policy,
		runner:     cfg.Runner,
	}
}

func (r *Runtime) Describe() sandbox.Descriptor {
	return sandbox.CloneDescriptor(r.descriptor)
}

func (r *Runtime) FileSystem() sandbox.FileSystem {
	return r.FileSystemFor(sandbox.Constraints{})
}

func (r *Runtime) FileSystemFor(constraints sandbox.Constraints) sandbox.FileSystem {
	if r.baseFS == nil || r.policy == nil {
		return r.baseFS
	}
	return policyfs.New(r.baseFS, func() policy.Policy {
		return r.policy(sandbox.NormalizeConstraints(constraints))
	})
}

func (r *Runtime) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return sandbox.CommandResult{}, err
	}
	req.Dir = sandbox.CommandDirectory(r.cwd, req.Dir)
	if req.TTY {
		session, err := r.Start(ctx, req)
		if err != nil {
			return sandbox.CommandResult{}, err
		}
		return executil.WaitSession(ctx, session, req.Stdin)
	}
	if r.runner == nil {
		return sandbox.CommandResult{}, fmt.Errorf("sandbox: backend %q runner is unavailable", r.backend)
	}
	if err := executil.ValidateCommandWorkDir(req.Dir); err != nil {
		return sandbox.CommandResult{Route: sandbox.RouteSandbox, Backend: r.backend}, err
	}
	result, err := r.runner.Run(ctx, sandbox.CloneRequest(req))
	if result.Route == "" {
		result.Route = sandbox.RouteSandbox
	}
	if result.Backend == "" {
		result.Backend = r.backend
	}
	return result, executil.CommandWorkDirStartError(req.Dir, err)
}

func (r *Runtime) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return nil, err
	}
	req.Dir = sandbox.CommandDirectory(r.cwd, req.Dir)
	if r.runner == nil {
		return nil, fmt.Errorf("sandbox: backend %q runner is unavailable", r.backend)
	}
	if err := executil.ValidateCommandWorkDir(req.Dir); err != nil {
		return nil, err
	}
	sessionID, err := r.runner.StartAsync(ctx, sandbox.CloneRequest(req))
	if err != nil {
		return nil, executil.CommandWorkDirStartError(req.Dir, err)
	}
	return &runtimeSession{backend: r.backend, runner: r.runner, sessionID: strings.TrimSpace(sessionID)}, nil
}

func (r *Runtime) OpenSession(id string) (sandbox.Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("sandbox: session id is required")
	}
	if _, err := r.runner.GetSessionStatus(id); err != nil {
		return nil, err
	}
	return &runtimeSession{backend: r.backend, runner: r.runner, sessionID: id}, nil
}

func (r *Runtime) OpenSessionRef(ref sandbox.SessionRef) (sandbox.Session, error) {
	ref = sandbox.CloneSessionRef(ref)
	if ref.Backend != "" && ref.Backend != r.backend {
		return nil, fmt.Errorf("sandbox: backend %q is unsupported by %q runtime", ref.Backend, r.backend)
	}
	return r.OpenSession(ref.SessionID)
}

func (r *Runtime) SupportedBackends() []sandbox.Backend {
	return []sandbox.Backend{r.backend}
}

func (r *Runtime) Status() sandbox.Status {
	return sandbox.CloneStatus(r.status)
}

func (r *Runtime) Close() error {
	if r.runner == nil {
		return nil
	}
	return r.runner.Close()
}

type runtimeSession struct {
	backend   sandbox.Backend
	runner    Runner
	sessionID string
}

func (s *runtimeSession) Ref() sandbox.SessionRef {
	return sandbox.SessionRef{Backend: s.backend, SessionID: s.sessionID}
}

func (s *runtimeSession) Terminal() sandbox.TerminalRef {
	return sandbox.TerminalRef{Backend: s.backend, SessionID: s.sessionID, TerminalID: s.sessionID}
}

func (s *runtimeSession) WriteInput(_ context.Context, input []byte) error {
	return s.runner.WriteInput(s.sessionID, input)
}

func (s *runtimeSession) ReadOutput(_ context.Context, stdoutMarker, stderrMarker int64) ([]byte, []byte, int64, int64, error) {
	return s.runner.ReadOutput(s.sessionID, stdoutMarker, stderrMarker)
}

func (s *runtimeSession) AwaitOutput(ctx context.Context, cursor sandbox.OutputCursor) (sandbox.OutputObservation, error) {
	observation, err := s.runner.AwaitOutput(ctx, s.sessionID, cursor)
	if err != nil {
		return sandbox.OutputObservation{}, err
	}
	return sandbox.CloneOutputObservation(sandbox.OutputObservation{
		Cursor: observation.Cursor,
		Status: translateStatus(s.backend, s.sessionID, observation.Status),
	}), nil
}

func (s *runtimeSession) Status(_ context.Context) (sandbox.SessionStatus, error) {
	status, err := s.runner.GetSessionStatus(s.sessionID)
	if err != nil {
		return sandbox.SessionStatus{}, err
	}
	return translateStatus(s.backend, s.sessionID, status), nil
}

func (s *runtimeSession) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout <= 0 {
		return s.Status(ctx)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := s.runner.WaitSession(waitCtx, s.sessionID, timeout); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return s.Status(ctx)
		}
		if sandbox.IsCommandExit(err) || plainCommandExitError(err) {
			return s.Status(ctx)
		}
		return sandbox.SessionStatus{}, err
	}
	return s.Status(ctx)
}

func (s *runtimeSession) Result(ctx context.Context) (sandbox.CommandResult, error) {
	result, err := s.runner.WaitSession(ctx, s.sessionID, 0)
	if result.Route == "" {
		result.Route = sandbox.RouteSandbox
	}
	if result.Backend == "" {
		result.Backend = s.backend
	}
	if plainCommandExitError(err) {
		err = sandbox.MarkCommandExit(err)
	}
	return result, err
}

func plainCommandExitError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.TrimSpace(err.Error())
	return strings.HasPrefix(text, "exit status ") ||
		strings.HasPrefix(text, "signal: ") ||
		strings.HasPrefix(text, "process exited with code ")
}

func (s *runtimeSession) Terminate(_ context.Context) error {
	return s.runner.TerminateSession(s.sessionID)
}

func translateStatus(backend sandbox.Backend, sessionID string, status SessionStatus) sandbox.SessionStatus {
	return sandbox.SessionStatus{
		SessionRef:    sandbox.SessionRef{Backend: backend, SessionID: sessionID},
		Terminal:      sandbox.TerminalRef{Backend: backend, SessionID: sessionID, TerminalID: sessionID},
		Running:       status.State == SessionStateRunning,
		SupportsInput: status.TTY && status.State == SessionStateRunning,
		ExitCode:      status.ExitCode,
		StartedAt:     status.StartTime,
		UpdatedAt:     status.LastActivity,
	}
}
