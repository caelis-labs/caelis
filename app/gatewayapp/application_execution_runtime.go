package gatewayapp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/sandboxrouter"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

// validateApplicationExecutionPlatform requires an ordinary native backend for
// application execution, using the same platform selection as ordinary Sessions.
func validateApplicationExecutionPlatform(execution string) error {
	switch execution {
	case "tools-only":
		return nil
	case "workspace-write":
		if _, err := sandboxrouter.Current(""); err != nil {
			return errorcode.Wrap(errorcode.Unsupported, "gatewayapp: application native execution requires a supported native sandbox", err)
		}
		return nil
	default:
		return errorcode.New(errorcode.InvalidArgument, "gatewayapp: invalid application execution profile")
	}
}

// applicationExecutionRuntime binds the ordinary native sandbox to the Session
// activation and its immutable directories. Permissions use the native policy.
type applicationExecutionRuntime struct {
	sandbox.Runtime
	cwd        string
	access     []string
	fullAccess bool
	closed     atomic.Bool
}

func newApplicationExecutionRuntime(cwd, storeDir, authorityDir string, profile sessionprofile.Profile, execution *sandbox.ExecutionConfig) (*applicationExecutionRuntime, error) {
	cfg := sandbox.Config{CWD: cwd, StateDir: storeDir, HostAuthorityDir: authorityDir, Execution: execution, BaseEnv: runtimeCommandEnvironment()}
	rt, _, err := newSessionSandbox(cfg, "", &profile)
	if err != nil {
		return nil, err
	}
	bound, ok := rt.(*applicationExecutionRuntime)
	if !ok {
		return nil, errors.New("workspace execution is unavailable")
	}
	return bound, nil
}

// newSessionSandbox builds a single platform runtime. A creation-bound scope
// additionally pins canonical directories and checks them before effects.
func newSessionSandbox(cfg sandbox.Config, backend sandbox.Backend, bound *sessionprofile.Profile) (sandbox.Runtime, sandbox.Config, error) {
	var access []string
	if bound != nil {
		if err := validateApplicationExecutionPlatform(bound.Execution); err != nil {
			return nil, cfg, err
		}
		if bound.Execution == "tools-only" {
			cfg.WritableRoots = nil
			return nil, cfg, nil
		}
		if err := validateApplicationDirectory(cfg.CWD); err != nil {
			return nil, cfg, err
		}
		for _, entry := range bound.Workspace.Access {
			if err := validateApplicationDirectory(entry.Path); err != nil {
				return nil, cfg, err
			}
		}
		cfg.CWD = filepath.Clean(cfg.CWD)
		var err error
		cfg.WritableRoots, access, err = applicationWorkspaceAccess(bound.Workspace.Access, cfg.CWD)
		if err != nil {
			return nil, cfg, err
		}
		if bound.Permissions.Mode == "danger-full-access" {
			backend = sandbox.BackendHost
		}
	}
	route, err := sandboxrouter.Current(backend)
	if err != nil {
		return nil, cfg, err
	}
	cfg = route.Configure(cfg)
	rt, err := sandbox.New(cfg)
	if err != nil {
		return nil, cfg, err
	}
	if bound != nil {
		rt = &applicationExecutionRuntime{Runtime: rt, cwd: cfg.CWD, access: access, fullAccess: backend == sandbox.BackendHost}
	}
	return rt, cfg, nil
}

// validateApplicationDirectory rejects redirection of a creation-bound canonical
// directory, including Windows junctions, at activation and before later effects.
func validateApplicationDirectory(path string) error {
	resolved, err := workspaceidentity.CanonicalDirectory(path)
	if err != nil {
		return err
	}
	if resolved != filepath.Clean(path) {
		return errors.New("gatewayapp: application directory binding changed since Session admission")
	}
	return nil
}

// applicationWorkspaceAccess resolves and verifies additional directories at
// creation and again at activation. The bound CWD is always writable; read-only
// entries only identify working directories, not a hard read ceiling.
func applicationWorkspaceAccess(entries []sessionprofile.WorkspaceAccess, cwd string) ([]string, []string, error) {
	writable := []string{cwd}
	access := make([]string, 0, len(entries))
	seen := map[string]string{cwd: "read-write"}
	for _, entry := range entries {
		if !filepath.IsAbs(entry.Path) || (entry.Mode != "read-only" && entry.Mode != "read-write") {
			return nil, nil, errors.New("gatewayapp: application access requires absolute directory and supported mode")
		}
		resolved, err := workspaceidentity.CanonicalDirectory(entry.Path)
		if err != nil {
			return nil, nil, err
		}
		if previous, exists := seen[resolved]; exists {
			if previous != entry.Mode {
				return nil, nil, errors.New("gatewayapp: conflicting access permissions for one directory")
			}
			continue
		}
		seen[resolved] = entry.Mode
		access = append(access, resolved)
		if entry.Mode == "read-write" {
			writable = append(writable, resolved)
		}
	}
	return writable, access, nil
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (r *applicationExecutionRuntime) command(req sandbox.CommandRequest) (sandbox.CommandRequest, error) {
	if req.Dir == "" {
		req.Dir = r.cwd
	}
	if !filepath.IsAbs(req.Dir) {
		req.Dir = filepath.Join(r.cwd, req.Dir)
	}
	resolved, err := workspaceidentity.CanonicalDirectory(req.Dir)
	if err != nil {
		return req, err
	}
	// A policy-approved require_escalated call uses the ordinary Host route;
	// its workdir may be outside the default declared sandbox directories.
	allowed := r.fullAccess || req.Constraints.Route == sandbox.RouteHost || pathWithin(r.cwd, resolved)
	for _, root := range r.access {
		allowed = allowed || pathWithin(root, resolved)
	}
	if !allowed {
		return req, errors.New("gatewayapp: command working directory is outside configured application directories")
	}
	req.Dir = resolved
	return req, nil
}

// FileSystemFor retains the selected SDK policy filesystem while checking the
// activation lifecycle and directory binding at each filesystem effect.
func (r *applicationExecutionRuntime) FileSystemFor(constraints sandbox.Constraints) sandbox.FileSystem {
	if provider, ok := r.Runtime.(sandbox.FileSystemProvider); ok {
		return sessionBoundFileSystem{FileSystem: provider.FileSystemFor(constraints), runtime: r}
	}
	return sessionBoundFileSystem{FileSystem: r.Runtime.FileSystem(), runtime: r}
}

func (r *applicationExecutionRuntime) FileSystem() sandbox.FileSystem {
	return sessionBoundFileSystem{FileSystem: r.Runtime.FileSystem(), runtime: r}
}

type sessionBoundFileSystem struct {
	sandbox.FileSystem
	runtime *applicationExecutionRuntime
}

func (f sessionBoundFileSystem) check() error {
	if err := f.runtime.checkActive(context.Background()); err != nil {
		return err
	}
	if f.FileSystem == nil {
		return errorcode.New(errorcode.Unavailable, "gatewayapp: Session sandbox filesystem is unavailable")
	}
	return nil
}

func (f sessionBoundFileSystem) Getwd() (string, error) {
	if err := f.check(); err != nil {
		return "", err
	}
	return f.FileSystem.Getwd()
}

func (f sessionBoundFileSystem) UserHomeDir() (string, error) {
	if err := f.check(); err != nil {
		return "", err
	}
	return f.FileSystem.UserHomeDir()
}

func (f sessionBoundFileSystem) Open(path string) (*os.File, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.FileSystem.Open(path)
}
func (f sessionBoundFileSystem) ReadDir(path string) ([]os.DirEntry, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.FileSystem.ReadDir(path)
}
func (f sessionBoundFileSystem) Stat(path string) (os.FileInfo, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.FileSystem.Stat(path)
}
func (f sessionBoundFileSystem) ReadFile(path string) ([]byte, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.FileSystem.ReadFile(path)
}
func (f sessionBoundFileSystem) WriteFile(path string, data []byte, mode os.FileMode) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.FileSystem.WriteFile(path, data, mode)
}
func (f sessionBoundFileSystem) MkdirAll(path string, mode os.FileMode) error {
	if err := f.check(); err != nil {
		return err
	}
	fsys, ok := f.FileSystem.(interface {
		MkdirAll(string, os.FileMode) error
	})
	if !ok {
		return errors.New("gatewayapp: sandbox filesystem cannot create directories")
	}
	return fsys.MkdirAll(path, mode)
}
func (f sessionBoundFileSystem) Glob(pattern string) ([]string, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.FileSystem.Glob(pattern)
}
func (f sessionBoundFileSystem) WalkDir(path string, visit fs.WalkDirFunc) error {
	if err := f.check(); err != nil {
		return err
	}
	return f.FileSystem.WalkDir(path, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := f.check(); err != nil {
			return err
		}
		return visit(path, entry, walkErr)
	})
}

func (r *applicationExecutionRuntime) checkActive(ctx context.Context) error {
	if r.closed.Load() {
		return errors.New("gatewayapp: Session execution runtime is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateApplicationDirectory(r.cwd); err != nil {
		return err
	}
	for _, root := range r.access {
		if err := validateApplicationDirectory(root); err != nil {
			return err
		}
	}
	return nil
}

func (r *applicationExecutionRuntime) Run(ctx context.Context, req sandbox.CommandRequest) (sandbox.CommandResult, error) {
	if err := r.checkActive(ctx); err != nil {
		return sandbox.CommandResult{}, err
	}
	req, err := r.command(req)
	if err != nil {
		return sandbox.CommandResult{}, err
	}
	if err := r.checkActive(ctx); err != nil {
		return sandbox.CommandResult{}, err
	}
	return r.Runtime.Run(ctx, req)
}

func (r *applicationExecutionRuntime) Start(ctx context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	if err := r.checkActive(ctx); err != nil {
		return nil, err
	}
	req, err := r.command(req)
	if err != nil {
		return nil, err
	}
	if err := r.checkActive(ctx); err != nil {
		return nil, err
	}
	opened, err := r.Runtime.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return applicationExecutionSession{Session: opened, runtime: r}, nil
}

func (r *applicationExecutionRuntime) OpenSession(id string) (sandbox.Session, error) {
	opened, err := r.Runtime.OpenSession(id)
	if err != nil {
		return nil, err
	}
	return applicationExecutionSession{Session: opened, runtime: r}, nil
}

func (r *applicationExecutionRuntime) OpenSessionRef(ref sandbox.SessionRef) (sandbox.Session, error) {
	opened, err := r.Runtime.OpenSessionRef(ref)
	if err != nil {
		return nil, err
	}
	return applicationExecutionSession{Session: opened, runtime: r}, nil
}

type applicationExecutionSession struct {
	sandbox.Session
	runtime *applicationExecutionRuntime
}

func (s applicationExecutionSession) WriteInput(ctx context.Context, input []byte) error {
	if err := s.runtime.checkActive(ctx); err != nil {
		return err
	}
	return s.Session.WriteInput(ctx, input)
}

func (r *applicationExecutionRuntime) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	return r.Runtime.Close()
}
