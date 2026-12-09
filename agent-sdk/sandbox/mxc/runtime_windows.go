//go:build windows

// Package mxc implements the Windows ProcessContainer sandbox backend.
package mxc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policyfs"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/google/uuid"
)

type factory struct{}

func (factory) Backend() sandbox.Backend { return sandbox.BackendWindowsMXC }

func (factory) Build(cfg sandbox.Config) (sandbox.Runtime, error) { return New(cfg) }

func init() { sandbox.RegisterBuiltInBackendFactory(factory{}) }

type runtimeState struct {
	cfg          sandbox.Config
	baseFS       sandbox.FileSystem
	baseEnv      sandbox.EnvironmentSnapshot
	helper       string
	library      string
	private      string
	temporary    string
	enumerate    bool
	hostLoopback bool
	mu           sync.Mutex
	closeMu      sync.Mutex
	aliasWarning sync.Once
	closed       bool
	sessions     map[string]*session
}

type launchMode int

const (
	launchSession launchMode = iota
	launchRun
	launchWorkspaceProbe
)

// New binds a ProcessContainer runtime to a workspace using cached Host capabilities.
func New(cfg sandbox.Config) (sandbox.Runtime, error) {
	caps, err := nativeCapabilities()
	if err != nil {
		return nil, err
	}
	cfg = sandbox.NormalizeConfig(cfg)
	if err := sandbox.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.ResourceLimits != nil && cfg.ResourceLimits.ReadPaths != nil {
		return nil, fmt.Errorf("MXC cannot enforce a mandatory read ceiling")
	}
	base, err := host.New(host.Config{CWD: cfg.CWD})
	if err != nil {
		return nil, err
	}
	r := &runtimeState{cfg: cfg, baseFS: base.FileSystem(), helper: caps.helper,
		enumerate: caps.enumerate, hostLoopback: caps.hostLoopback, sessions: make(map[string]*session)}
	if err := r.initialize(); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

func (r *runtimeState) initialize() error {
	var err error
	parent := r.cfg.StateDir
	if parent != "" {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return err
		}
	}
	r.private, err = os.MkdirTemp(parent, "caelis-mxc-")
	if err != nil {
		return err
	}
	if _, err := r.filesystemPolicy(r.cfg.CWD, sandbox.Constraints{}); err != nil {
		return err
	}
	r.library, err = stageLibrary(r.private)
	if err != nil {
		return err
	}
	var tempParent string
	if limits := r.cfg.ResourceLimits; limits != nil {
		if len(limits.WritePaths) == 0 || !filepath.IsAbs(limits.WritePaths[0]) {
			return fmt.Errorf("MXC resource limits require a writable temporary directory")
		}
		tempParent = limits.WritePaths[0]
	}
	r.temporary, err = os.MkdirTemp(tempParent, "caelis-mxc-work-")
	if err != nil {
		return err
	}
	defaults := map[string]string{"TEMP": r.temporary, "TMP": r.temporary, "TMPDIR": r.temporary}
	baseEnv := sandbox.NewEnvironmentSnapshot(nil, r.cfg.BaseEnv).ForCommand(sandbox.CommandRequest{})
	if _, ok := envValue(baseEnv, "PATHEXT"); !ok {
		defaults["PATHEXT"] = ".COM;.EXE;.BAT;.CMD"
	}
	base := sandbox.NewEnvironmentSnapshot(nil, baseEnv).Build(nil, defaults)
	r.baseEnv = sandbox.NewEnvironmentSnapshot(r.cfg.Execution, base)
	if r.cfg.SkipAvailabilityProbe {
		return nil
	}
	// Verify the workspace policy with a fixed command before binding the selected
	// backend. Failure here cannot cause another execution of the user's command.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := r.start(ctx, sandbox.CommandRequest{}, launchWorkspaceProbe)
	if err == nil {
		_, err = waitForResult(ctx, s)
	}
	if err != nil {
		return errorcode.Wrap(errorcode.Unavailable, fmt.Sprintf("prepare MXC workspace container: %v", err), err)
	}
	return nil
}

func (r *runtimeState) Describe() sandbox.Descriptor {
	return sandbox.Descriptor{
		Backend: sandbox.BackendWindowsMXC, Isolation: sandbox.IsolationProcess,
		Capabilities:       sandbox.CapabilitySet{FileSystem: true, CommandExec: true, AsyncSessions: true, TTY: true, NetworkControl: true, PathPolicy: true, EnvPolicy: true},
		DefaultConstraints: sandbox.Constraints{Backend: sandbox.BackendWindowsMXC, Route: sandbox.RouteSandbox, Isolation: sandbox.IsolationProcess, Permission: sandbox.PermissionWorkspaceWrite, Network: sandbox.NetworkEnabled},
	}
}

func (r *runtimeState) Status() sandbox.Status {
	return sandbox.Status{RequestedBackend: r.cfg.RequestedBackend, ResolvedBackend: sandbox.BackendWindowsMXC}
}

func (r *runtimeState) SupportedBackends() []sandbox.Backend {
	return []sandbox.Backend{sandbox.BackendWindowsMXC}
}

func (r *runtimeState) FileSystem() sandbox.FileSystem { return r.FileSystemFor(sandbox.Constraints{}) }

func (r *runtimeState) FileSystemFor(constraints sandbox.Constraints) sandbox.FileSystem {
	p, err := r.filesystemPlan(r.cfg.CWD, constraints, false)
	if err != nil {
		return nil
	}
	return policyfs.New(r.baseFS, func() policy.Policy { return p })
}

func (r *runtimeState) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	s, err := r.start(ctx, req, launchRun)
	if err != nil {
		return sandbox.CommandResult{Backend: sandbox.BackendWindowsMXC, Route: sandbox.RouteSandbox, ExitCode: -1}, err
	}
	return waitForResult(ctx, s)
}

func waitForResult(ctx context.Context, s *session) (sandbox.CommandResult, error) {
	const cleanupTimeout = 2 * processDrainTimeout
	waitCtx := ctx
	if s.timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, s.started.Add(s.timeout).Add(cleanupTimeout))
		defer cancel()
	}
	select {
	case <-s.done:
		return s.Result(ctx)
	case <-s.rootDone:
		// The command has exited. Bound the caller's wait independently of
		// the collector, which still owns the Job and output readers.
		cleanupCtx, cancel := context.WithTimeout(waitCtx, cleanupTimeout)
		defer cancel()
		select {
		case <-s.done:
			return s.Result(ctx)
		case <-cleanupCtx.Done():
			result, err := s.Result(ctx)
			return result, errors.Join(ctx.Err(), err)
		}
	case <-waitCtx.Done():
		if ctx.Err() == nil {
			result, err := s.Result(ctx)
			return result, errors.Join(waitCtx.Err(), err)
		}
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		err := s.Terminate(cancelCtx)
		result, resultErr := s.Result(cancelCtx)
		return result, errors.Join(ctx.Err(), err, resultErr)
	}
}

func (r *runtimeState) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	s, err := r.start(ctx, req, launchSession)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (r *runtimeState) start(ctx context.Context, req sandbox.CommandRequest, mode launchMode) (*session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req = sandbox.CloneRequest(req)
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return nil, err
	}
	data, err := r.request(ctx, req, mode == launchWorkspaceProbe)
	if err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	if len(encoded) > payloadLimit {
		return nil, fmt.Errorf("MXC request exceeds the launcher limit")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, fmt.Errorf("MXC runtime is closed")
	}
	id := uuid.NewString()
	resultPath := filepath.Join(r.private, id+".json")
	cmd := exec.Command(r.helper, helperArgument, "run", r.library, resultPath)
	cmd.Dir = r.private
	cmd.Env = bootstrapEnvironment(encoded)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	proc, err := startProcess(cmd, req.TTY, mode == launchRun && len(req.Stdin) > 0)
	if err != nil {
		return nil, err
	}
	s := newSession(id, req, resultPath, proc, mode != launchSession && r.cfg.BoundedRun)
	r.sessions[id] = s
	go r.collect(s, mode != launchSession)
	if mode == launchRun && len(req.Stdin) > 0 {
		go s.feed(req.Stdin, !req.TTY)
	}
	return s, nil
}

func (r *runtimeState) collect(s *session, syncRun bool) {
	s.collect()
	r.mu.Lock()
	if syncRun || r.closed {
		delete(r.sessions, s.ref.SessionID)
	}
	cleanup := r.closed && len(r.sessions) == 0
	r.mu.Unlock()
	if cleanup {
		r.closeMu.Lock()
		_ = r.removeDirectories()
		r.closeMu.Unlock()
	}
}

func (r *runtimeState) OpenSession(id string) (sandbox.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil && !r.closed {
		return s, nil
	}
	return nil, fmt.Errorf("MXC session %q is unavailable", id)
}

func (r *runtimeState) OpenSessionRef(ref sandbox.SessionRef) (sandbox.Session, error) {
	if ref.Backend != "" && ref.Backend != sandbox.BackendWindowsMXC {
		return nil, fmt.Errorf("MXC cannot open a %q session", ref.Backend)
	}
	return r.OpenSession(ref.SessionID)
}

func (r *runtimeState) Close() error {
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	r.mu.Lock()
	r.closed = true
	sessions := maps.Clone(r.sessions)
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	for id, s := range sessions {
		err = errors.Join(err, s.Terminate(ctx))
		select {
		case <-s.done:
			r.mu.Lock()
			delete(r.sessions, id)
			r.mu.Unlock()
		default:
			err = errors.Join(err, fmt.Errorf("MXC session %s is still stopping", id))
		}
	}
	r.mu.Lock()
	empty := len(r.sessions) == 0
	r.mu.Unlock()
	if empty {
		err = errors.Join(err, r.removeDirectories())
	}
	return err
}

func (r *runtimeState) removeDirectories() error {
	var err error
	for _, path := range []string{r.temporary, r.private} {
		if path != "" {
			err = errors.Join(err, os.RemoveAll(path))
		}
	}
	return err
}
