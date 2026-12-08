//go:build windows

// Package mxc implements the Windows ProcessContainer sandbox backend.
package mxc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policyfs"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/google/uuid"
	"golang.org/x/sys/windows"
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
	denyPaths    bool
	enumerate    bool
	hostLoopback bool
	mu           sync.Mutex
	closeMu      sync.Mutex
	closed       bool
	sessions     map[string]*session
}

// New probes native PSEC and constructs a ProcessContainer runtime without Host execution.
func New(cfg sandbox.Config) (sandbox.Runtime, error) {
	if len(libraryImage) == 0 {
		return nil, errorcode.New(errorcode.Unavailable, "MXC SDK is not bundled in this build")
	}
	if windows.RtlGetVersion().BuildNumber < 26100 {
		return nil, errorcode.New(errorcode.Unavailable, "native ProcessContainer is unavailable on this Windows build")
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
	helper, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(helper) {
		return nil, fmt.Errorf("MXC helper requires an absolute executable path")
	}
	r := &runtimeState{cfg: cfg, baseFS: base.FileSystem(), baseEnv: sandbox.NewEnvironmentSnapshot(cfg.Execution, cfg.BaseEnv), helper: helper, sessions: make(map[string]*session)}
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
	r.library = filepath.Join(r.private, "mxc_ffi.dll")
	if err := os.WriteFile(r.library, libraryImage, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(r.private, "MXC-LICENSE.md"), libraryLicense, 0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.helper, helperArgument, "probe", r.library, "-")
	cmd.Dir = r.private
	cmd.SysProcAttr = hiddenConsole()
	raw, err := cmd.Output()
	if err != nil {
		return errorcode.Wrap(errorcode.Unavailable, "probe MXC ProcessContainer", err)
	}
	var backends []nativeBackend
	if json.Unmarshal(raw, &backends) != nil {
		return fmt.Errorf("invalid MXC discovery response")
	}
	for _, backend := range backends {
		if backend.Backend != "processcontainer" {
			continue
		}
		for _, value := range backend.Capabilities {
			switch strings.ToLower(strings.ReplaceAll(value, "_", "")) {
			case "filesystemdeniedpaths":
				r.denyPaths = true
			case "filesystemenumeratepaths":
				r.enumerate = true
			case "ingresshostloopbackallow":
				r.hostLoopback = true
			}
		}
		if !r.denyPaths {
			return errorcode.New(errorcode.Unavailable, "MXC ProcessContainer cannot protect Host state on this host")
		}
		if _, err := r.filesystemPlan(r.cfg.CWD, sandbox.Constraints{}); err != nil {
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
		return nil
	}
	return errorcode.New(errorcode.Unavailable, "native PSEC ProcessContainer is unavailable")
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
	p, err := r.filesystemPlan(r.cfg.CWD, constraints)
	if err != nil {
		return nil
	}
	return policyfs.New(r.baseFS, func() policy.Policy { return p })
}

func (r *runtimeState) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	s, err := r.start(ctx, req, true)
	if err != nil {
		return sandbox.CommandResult{Backend: sandbox.BackendWindowsMXC, Route: sandbox.RouteSandbox, ExitCode: -1}, err
	}
	defer func() {
		select {
		case <-s.done:
			r.mu.Lock()
			delete(r.sessions, s.ref.SessionID)
			r.mu.Unlock()
		default:
		}
	}()
	select {
	case <-s.done:
		return s.Result(ctx)
	case <-ctx.Done():
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		err := s.Terminate(cancelCtx)
		result, resultErr := s.Result(cancelCtx)
		return result, errors.Join(ctx.Err(), err, resultErr)
	}
}

func (r *runtimeState) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	return r.start(ctx, req, false)
}

func (r *runtimeState) start(ctx context.Context, req sandbox.CommandRequest, syncRun bool) (*session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req = sandbox.CloneRequest(req)
	if err := sandbox.ValidateCommandEnvironment(req); err != nil {
		return nil, err
	}
	data, err := r.request(req)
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
	proc, err := startProcess(cmd, req.TTY, syncRun && len(req.Stdin) > 0)
	if err != nil {
		return nil, err
	}
	s := newSession(id, req, resultPath, proc, syncRun && r.cfg.BoundedRun)
	r.sessions[id] = s
	go s.collect()
	if syncRun && len(req.Stdin) > 0 {
		go s.feed(req.Stdin, !req.TTY)
	}
	return s, nil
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
		if stopErr := s.Terminate(ctx); stopErr != nil {
			err = errors.Join(err, stopErr)
			continue
		}
		select {
		case <-s.done:
			r.mu.Lock()
			delete(r.sessions, id)
			r.mu.Unlock()
		default:
			err = errors.Join(err, fmt.Errorf("MXC session %s is still stopping", id))
		}
	}
	if err == nil {
		for _, path := range []string{r.temporary, r.private} {
			if path != "" {
				err = errors.Join(err, os.RemoveAll(path))
			}
		}
	}
	return err
}
