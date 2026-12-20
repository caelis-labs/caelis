package sandbox

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// FileSystem defines file operations shared by tool runtimes and ACP bridges.
type FileSystem interface {
	Getwd() (string, error)
	UserHomeDir() (string, error)
	// Open returns a regular file for reading. Use ReadDir, Glob, or WalkDir
	// to enumerate directories under the selected filesystem policy.
	Open(path string) (*os.File, error)
	ReadDir(path string) ([]os.DirEntry, error)
	Stat(path string) (os.FileInfo, error)
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	Glob(pattern string) ([]string, error)
	WalkDir(root string, fn fs.WalkDirFunc) error
}

// Permission identifies one requested sandbox permission level.
type Permission string

const (
	PermissionDefault        Permission = "default"
	PermissionWorkspaceWrite Permission = "workspace_write"
	PermissionFullAccess     Permission = "danger_full_access"
)

// Backend identifies one concrete sandbox backend implementation.
type Backend string

const (
	BackendHost     Backend = "host"
	BackendSeatbelt Backend = "seatbelt"
	BackendBwrap    Backend = "bwrap"
	BackendWindows  Backend = "windows"
	// BackendWindowsMXC selects the native Windows ProcessContainer backend.
	BackendWindowsMXC Backend = "windows-mxc"
	// BackendWindowsElevated is a legacy alias normalized to BackendWindows.
	BackendWindowsElevated Backend = "windows-elevated"
	BackendCustom          Backend = "custom"
)

// CanonicalBackend normalizes backend names and legacy aliases into the stable
// backend identifiers used by sandbox routing and diagnostics. Empty, auto, and
// default all mean no explicit backend request. Unknown backends retain their
// trimmed spelling so external factory registration keys remain addressable.
func CanonicalBackend(backend Backend) Backend {
	text := strings.ToLower(strings.TrimSpace(string(backend)))
	switch text {
	case "", "auto", "default":
		return ""
	case "host":
		return BackendHost
	case "seatbelt":
		return BackendSeatbelt
	case "bwrap":
		return BackendBwrap
	case "windows", "windows-restricted-token", "windows_restricted_token", "windows-elevated", "windows_elevated", "windows elevated", "elevated":
		return BackendWindows
	case "windows-mxc", "mxc":
		return BackendWindowsMXC
	case "custom":
		return BackendCustom
	default:
		return Backend(strings.TrimSpace(string(backend)))
	}
}

// Route identifies one preferred execution route.
type Route string

const (
	RouteAuto    Route = ""
	RouteHost    Route = "host"
	RouteSandbox Route = "sandbox"
)

// Isolation identifies the isolation family provided by one backend.
type Isolation string

const (
	IsolationHost      Isolation = "host"
	IsolationProcess   Isolation = "process"
	IsolationContainer Isolation = "container"
)

// Network identifies the desired network policy for one execution request.
type Network string

const (
	NetworkInherit  Network = "inherit"
	NetworkEnabled  Network = "enabled"
	NetworkDisabled Network = "disabled"
)

// PathAccess identifies one path policy grant.
type PathAccess string

const (
	PathAccessReadWrite PathAccess = "read_write"
	PathAccessHidden    PathAccess = "hidden"
	// PathAccessWriteFile binds a single file mutation to the approved
	// logical path and its resolved physical destination. It grants no
	// directory, command or protected-path override.
	PathAccessWriteFile PathAccess = "write_file"
)

// PathRule is one abstract filesystem rule inspired by common sandbox backends
// such as seatbelt and bwrap.
type PathRule struct {
	Path   string     `json:"path,omitempty"`
	Access PathAccess `json:"access,omitempty"`
	// Physical is required for PathAccessWriteFile and is captured before approval.
	Physical string `json:"physical,omitempty"`
}

// CapabilitySet identifies which sandbox capability families one backend
// exposes. These are capability facts, not product policy decisions.
type CapabilitySet struct {
	FileSystem     bool `json:"file_system,omitempty"`
	CommandExec    bool `json:"command_exec,omitempty"`
	AsyncSessions  bool `json:"async_sessions,omitempty"`
	TTY            bool `json:"tty,omitempty"`
	NetworkControl bool `json:"network_control,omitempty"`
	PathPolicy     bool `json:"path_policy,omitempty"`
	EnvPolicy      bool `json:"env_policy,omitempty"`
}

// Constraints is the backend-neutral execution contract consumed by runtime,
// tools, and future policy.
type Constraints struct {
	Route      Route      `json:"route,omitempty"`
	Backend    Backend    `json:"backend,omitempty"`
	Permission Permission `json:"permission,omitempty"`
	Isolation  Isolation  `json:"isolation,omitempty"`
	Network    Network    `json:"network,omitempty"`
	PathRules  []PathRule `json:"path_rules,omitempty"`
}

// Descriptor describes one concrete sandbox backend and its default contract.
type Descriptor struct {
	Backend            Backend       `json:"backend,omitempty"`
	Isolation          Isolation     `json:"isolation,omitempty"`
	Capabilities       CapabilitySet `json:"capabilities,omitempty"`
	DefaultConstraints Constraints   `json:"default_constraints,omitempty"`
}

// ResourceLimits is an embedding-owned mandatory resource ceiling. It cannot
// be widened by command constraints or a Host/full-access request. ReadPaths
// optionally restricts reads to explicit roots (nil keeps backend defaults).
// Backends without enforcement reject construction.
// Windows enforces directory write limits but keeps its online-only network
// behavior; NetworkDisabled does not disable network access on Windows.
type ResourceLimits struct {
	// ReadPaths limits command and file API reads to these absolute non-root
	// paths on Seatbelt and Bubblewrap. An empty list grants no ordinary file
	// reads. Command construction requires the backend's bootstrap executable
	// and its dependencies to be readable. Bubblewrap requires each writable
	// bind to be covered because its writable binds also permit reads.
	// Seatbelt permits a root directory descriptor for loader bootstrap.
	// Same-user process environments remain outside the Seatbelt filesystem
	// ceiling. Other backends reject explicit read ceilings.
	ReadPaths  []string
	WritePaths []string
	Network    Network
}

// ExecutionConfig controls the environment and shell of commands on every route.
type ExecutionConfig struct {
	Environment EnvironmentConfig `json:"environment,omitempty"`
	Shell       ShellConfig       `json:"shell,omitempty"`
}

// EnvironmentConfig applies to the inherited environment at runtime creation.
// A nil Inherit defaults to true; false starts from an empty environment.
type EnvironmentConfig struct {
	Inherit *bool             `json:"inherit,omitempty"`
	Set     map[string]string `json:"set,omitempty"`
	Unset   []string          `json:"unset,omitempty"`
}

// ShellConfig selects a POSIX shell and opts into login initialization.
// The default is /bin/bash -c; login uses -lc. Windows uses PowerShell and
// rejects non-default shell options.
type ShellConfig struct {
	Path  string `json:"path,omitempty"`
	Login bool   `json:"login,omitempty"`
}

// Config configures one composed sandbox runtime.
type Config struct {
	// SkipAvailabilityProbe constructs the passive native backend without
	// launching it. Work-bearing Runtime activations must probe independently.
	SkipAvailabilityProbe bool `json:"-"`
	// InheritProcessGroup keeps native launchers in a one-shot worker's process
	// group. The embedding supervisor owns cancellation and group termination.
	InheritProcessGroup bool `json:"-"`
	// BoundedRun opts Windows non-interactive Run into request-owned output and
	// cleanup limits, including disabling the runtime's background ACL refresh.
	BoundedRun     bool             `json:"-"`
	ResourceLimits *ResourceLimits  `json:"-"`
	Execution      *ExecutionConfig `json:"execution,omitempty"`
	// BaseEnv replaces the ambient environment at runtime creation when non-nil.
	// An explicitly empty slice starts from no inherited entries.
	BaseEnv []string `json:"-"`

	CWD                 string    `json:"cwd,omitempty"`
	RequestedBackend    Backend   `json:"requested_backend,omitempty"`
	BackendCandidates   []Backend `json:"backend_candidates,omitempty"`
	FallbackInstallHint string    `json:"fallback_install_hint,omitempty"`
	// HelperPath selects a trusted self-exec binary for Seatbelt.
	// Seatbelt requires its process entry to dispatch seatbelt.MaybeRunInternalHelper;
	// the helper executable must be inside an explicit ResourceLimits.ReadPaths.
	HelperPath string `json:"helper_path,omitempty"`
	StateDir   string `json:"state_dir,omitempty"`
	// HostAuthorityDir optionally selects the Host-user authority base used by
	// platform sandboxes for cross-StateDir coordination. It is process
	// configuration, not workspace policy, and must remain outside every
	// sandbox-writable root.
	HostAuthorityDir string `json:"host_authority_dir,omitempty"`
	// WritableRoots are explicit write authorities. CWD identifies the command
	// workspace but never grants write access by itself.
	WritableRoots    []string `json:"writable_roots,omitempty"`
	ReadOnlySubpaths []string `json:"read_only_subpaths,omitempty"`
}

// Status reports backend selection and fallback state for one runtime.
type Status struct {
	RequestedBackend    Backend     `json:"requested_backend,omitempty"`
	ResolvedBackend     Backend     `json:"resolved_backend,omitempty"`
	FallbackToHost      bool        `json:"fallback_to_host,omitempty"`
	FallbackReason      string      `json:"fallback_reason,omitempty"`
	FallbackInstallHint string      `json:"fallback_install_hint,omitempty"`
	Setup               SetupStatus `json:"setup,omitempty"`
}

// SetupScope identifies the lifecycle scope of one backend setup check.
type SetupScope string

const (
	SetupScopeGlobal    SetupScope = "global"
	SetupScopeWorkspace SetupScope = "workspace"
)

// SetupStatus reports backend setup readiness without exposing platform-specific
// fields in the stable sandbox contract. Implementations can attach
// backend-specific values through Details and Counts.
type SetupStatus struct {
	Required bool              `json:"required,omitempty"`
	Error    string            `json:"error,omitempty"`
	Details  map[string]string `json:"details,omitempty"`
	Counts   map[string]int    `json:"counts,omitempty"`
	Checks   []SetupCheck      `json:"checks,omitempty"`
}

// SetupCheck reports one scoped setup requirement such as global backend
// infrastructure or per-workspace authorization.
type SetupCheck struct {
	Name      string            `json:"name,omitempty"`
	Scope     SetupScope        `json:"scope,omitempty"`
	Current   bool              `json:"current,omitempty"`
	Required  bool              `json:"required,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Error     string            `json:"error,omitempty"`
	Version   int               `json:"version,omitempty"`
	Root      string            `json:"root,omitempty"`
	UpdatedAt time.Time         `json:"updated_at,omitempty"`
	Details   map[string]string `json:"details,omitempty"`
	Counts    map[string]int    `json:"counts,omitempty"`
}

// OutputChunk is one stdout/stderr streaming fragment. Cursor is the
// cumulative backend byte marker for Stream after all raw bytes represented
// by Text. Async backends must set it so a consumer can atomically checkpoint
// rendered text with the ReadOutput resume marker.
type OutputChunk struct {
	Stream string `json:"stream,omitempty"`
	Text   string `json:"text,omitempty"`
	Cursor int64  `json:"cursor,omitempty"`
}

// CommandRequest is one command execution request.
type CommandRequest struct {
	Command     string        `json:"command,omitempty"`
	Dir         string        `json:"dir,omitempty"`
	Timeout     time.Duration `json:"timeout,omitempty"`
	IdleTimeout time.Duration `json:"idle_timeout,omitempty"`
	// TTY allocates a platform terminal (PTY on Unix, ConPTY on Windows),
	// merges terminal output into stdout, and keeps stdin available while the
	// session runs. Non-TTY asynchronous commands start with stdin closed.
	TTY      bool              `json:"tty,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	UnsetEnv []string          `json:"unset_env,omitempty"`
	Stdin    []byte            `json:"stdin,omitempty"`

	Constraints Constraints       `json:"constraints,omitempty"`
	OnOutput    func(OutputChunk) `json:"-"`
}

// CommandResult is one finished command execution result.
type CommandResult struct {
	Stdout   string  `json:"stdout,omitempty"`
	Stderr   string  `json:"stderr,omitempty"`
	Error    string  `json:"error,omitempty"`
	ExitCode int     `json:"exit_code,omitempty"`
	Route    Route   `json:"route,omitempty"`
	Backend  Backend `json:"backend,omitempty"`
}

// SessionRef identifies one async execution session.
type SessionRef struct {
	Backend   Backend `json:"backend,omitempty"`
	SessionID string  `json:"session_id,omitempty"`
}

// TerminalRef identifies one terminal-like output stream owned by one async
// command session.
type TerminalRef struct {
	Backend    Backend `json:"backend,omitempty"`
	SessionID  string  `json:"session_id,omitempty"`
	TerminalID string  `json:"terminal_id,omitempty"`
}

// SessionOutcome classifies settled results independently of the command exit
// code. Ordinary exits and backends reporting the legacy status leave it empty.
type SessionOutcome string

const (
	SessionOutcomeFailed    SessionOutcome = "failed"
	SessionOutcomeCancelled SessionOutcome = "cancelled"
	SessionOutcomeUnknown   SessionOutcome = "unknown_outcome"
)

// SessionStatus reports one async execution session state.
type SessionStatus struct {
	SessionRef
	Terminal      TerminalRef    `json:"terminal,omitempty"`
	Running       bool           `json:"running,omitempty"`
	SupportsInput bool           `json:"supports_input,omitempty"`
	ExitCode      int            `json:"exit_code,omitempty"`
	Outcome       SessionOutcome `json:"outcome,omitempty"`
	StartedAt     time.Time      `json:"started_at,omitempty"`
	UpdatedAt     time.Time      `json:"updated_at,omitempty"`
}

// OutputCursor identifies absolute byte offsets in one session's stdout and
// stderr streams. Each offset is measured in the bytes returned by that
// backend's ReadOutput implementation.
type OutputCursor struct {
	Stdout int64 `json:"stdout,omitempty"`
	Stderr int64 `json:"stderr,omitempty"`
}

// OutputReadWindow returns the absolute cursor where data begins and whether
// the requested marker predates the retained bytes returned by ReadOutput.
// Backends with bounded buffers expose retention loss through the invariant
// retainedStart = nextMarker - len(data), without changing the Session method
// shape or silently presenting a non-contiguous suffix as contiguous output.
func OutputReadWindow(marker int64, data []byte, nextMarker int64) (retainedStart int64, gapBefore bool) {
	marker = max(marker, 0)
	nextMarker = max(nextMarker, 0)
	retainedStart = max(nextMarker-int64(len(data)), 0)
	return retainedStart, marker < retainedStart
}

// OutputObservation reports that output advanced beyond a requested cursor or
// that the session reached a terminal state. Output remains non-consuming and
// is read separately through ReadOutput.
type OutputObservation struct {
	Cursor OutputCursor  `json:"cursor,omitempty"`
	Status SessionStatus `json:"status,omitempty"`
}

// Session represents one async command session.
type Session interface {
	Ref() SessionRef
	Terminal() TerminalRef
	// WriteInput is available only when Status reports SupportsInput. A
	// non-interactive session must reject input instead of retaining a hidden
	// stdin pipe that can leave the command waiting indefinitely.
	WriteInput(ctx context.Context, input []byte) error
	// ReadOutput returns the retained stdout/stderr bytes after each requested
	// marker and the new absolute markers. When a bounded backend has evicted
	// part of the requested range, callers detect the gap with OutputReadWindow.
	ReadOutput(ctx context.Context, stdoutMarker, stderrMarker int64) (stdout, stderr []byte, newStdoutMarker, newStderrMarker int64, err error)
	AwaitOutput(ctx context.Context, cursor OutputCursor) (OutputObservation, error)
	// Status reports the current producer state. A non-running status is a
	// settled exit: the process has exited, backend process-tree cleanup and
	// output reading have completed, and ExitCode is final. A termination
	// request by itself must keep reporting Running.
	Status(ctx context.Context) (SessionStatus, error)
	Wait(ctx context.Context, timeout time.Duration) (SessionStatus, error)
	Result(ctx context.Context) (CommandResult, error)
	Terminate(ctx context.Context) error
}

// Runner executes one command synchronously.
type Runner interface {
	Run(context.Context, CommandRequest) (CommandResult, error)
}

// AsyncRunner executes commands as resumable sessions.
type AsyncRunner interface {
	Runner
	Start(context.Context, CommandRequest) (Session, error)
	OpenSession(string) (Session, error)
}

// DescriptorProvider reports executor identity and static capabilities.
type DescriptorProvider interface {
	Describe() Descriptor
}

// FileSystemProvider grants filesystem access under explicit constraints.
type FileSystemProvider interface {
	FileSystem() FileSystem
	FileSystemFor(Constraints) FileSystem
}

// SessionRefOpener reattaches one fully qualified asynchronous execution
// session.
type SessionRefOpener interface {
	OpenSessionRef(SessionRef) (Session, error)
}

// BackendReporter lists and reports the selected sandbox backend.
type BackendReporter interface {
	SupportedBackends() []Backend
	Status() Status
}

// Runtime is the full reference execution boundary. Consumers should accept
// Runner, AsyncRunner, FileSystemProvider, or another narrow capability unless
// they genuinely need the aggregate lifecycle surface.
type Runtime interface {
	DescriptorProvider
	FileSystemProvider
	AsyncRunner
	SessionRefOpener
	BackendReporter
	Close() error
}

// SelectionStatusRuntime can report backend selection without performing
// backend-specific readiness checks.
type SelectionStatusRuntime interface {
	SelectionStatus() Status
}

func SelectionStatus(runtime Runtime) Status {
	if runtime == nil {
		return Status{}
	}
	if provider, ok := runtime.(SelectionStatusRuntime); ok {
		return CloneStatus(provider.SelectionStatus())
	}
	return CloneStatus(runtime.Status())
}

// PreparableRuntime is implemented by backends that need an explicit
// user-triggered setup step before normal sandboxed execution can run.
type PreparableRuntime interface {
	Prepare(context.Context) error
}

// RepairableRuntime is implemented by backends that can run an explicit
// user-triggered repair step. Implementations may request elevation only from
// this path, never from normal command execution or background preflight.
type RepairableRuntime interface {
	Repair(context.Context) error
}

// RepairVerification records where the repaired sandbox actually verified writes.
type RepairVerification struct {
	Scope string `json:"scope"`
	Path  string `json:"path"`
}

// PendingRecoveryRuntime schedules ordinary-token recovery of interrupted setup.
type PendingRecoveryRuntime interface {
	RecoverPending(context.Context)
}

// VerifiedRepairRuntime reports the probe performed by the explicit repair.
type VerifiedRepairRuntime interface {
	RepairAndVerify(context.Context) (RepairVerification, error)
}

// PreflightOptions controls best-effort setup checks that must not request
// elevation. Preflight can repair state only when the current user already has
// enough permissions to do so.
type PreflightOptions struct {
	AllowNonElevatedRepair bool `json:"allow_non_elevated_repair,omitempty"`
}

// PreflightRuntime is implemented by backends that can inspect or lightly repair
// setup state without prompting for elevation.
type PreflightRuntime interface {
	Preflight(context.Context, PreflightOptions) error
}

// RefreshableRuntime is implemented by backends that can run best-effort
// non-blocking maintenance such as ACL refresh or cache cleanup. Callers should
// invoke it from background paths only; command launch must not depend on it.
type RefreshableRuntime interface {
	Refresh(context.Context) error
}

// ResettableRuntime is implemented by backends that can remove local sandbox
// infrastructure through an explicit user-triggered maintenance command.
type ResettableRuntime interface {
	Reset(context.Context) error
}

// BackendFactory builds one concrete backend runtime.
type BackendFactory interface {
	Backend() Backend
	Build(Config) (Runtime, error)
}

var (
	backendFactoriesMu      sync.RWMutex
	backendFactories        = map[Backend]BackendFactory{}
	backendFactoryOrder     []Backend
	backendRegistrationErrs []error
)

// FuncRunner adapts one function into one Runner.
type FuncRunner func(context.Context, CommandRequest) (CommandResult, error)

func (f FuncRunner) Run(ctx context.Context, req CommandRequest) (CommandResult, error) {
	if f == nil {
		return CommandResult{}, nil
	}
	return CloneResult(f(ctx, CloneRequest(req)))
}

// CloneRequest returns one isolated copy of one command request.
func CloneRequest(in CommandRequest) CommandRequest {
	out := in
	out.Command = strings.TrimSpace(in.Command)
	out.Dir = strings.TrimSpace(in.Dir)
	out.Env = maps.Clone(in.Env)
	out.UnsetEnv = slices.Clone(in.UnsetEnv)
	out.Stdin = append([]byte(nil), in.Stdin...)
	out.Constraints = NormalizeConstraints(in.Constraints)
	return out
}

// CloneResult returns one isolated copy of one command result.
func CloneResult(in CommandResult, err error) (CommandResult, error) {
	out := in
	out.Stdout = in.Stdout
	out.Stderr = in.Stderr
	out.Backend = Backend(strings.TrimSpace(string(in.Backend)))
	return out, err
}

// CloneStatus returns one isolated copy of one runtime status.
func CloneStatus(in Status) Status {
	out := in
	out.RequestedBackend = Backend(strings.TrimSpace(string(in.RequestedBackend)))
	out.ResolvedBackend = Backend(strings.TrimSpace(string(in.ResolvedBackend)))
	out.FallbackReason = strings.TrimSpace(in.FallbackReason)
	out.FallbackInstallHint = strings.TrimSpace(in.FallbackInstallHint)
	out.Setup = CloneSetupStatus(in.Setup)
	return out
}

// CloneSetupStatus returns one isolated copy of one setup status.
func CloneSetupStatus(in SetupStatus) SetupStatus {
	out := in
	out.Error = strings.TrimSpace(in.Error)
	out.Details = cloneTrimmedStringMap(in.Details)
	out.Counts = maps.Clone(in.Counts)
	if len(in.Checks) > 0 {
		out.Checks = make([]SetupCheck, len(in.Checks))
		for i, check := range in.Checks {
			out.Checks[i] = CloneSetupCheck(check)
		}
	}
	return out
}

// CloneSetupCheck returns one isolated copy of one setup check.
func CloneSetupCheck(in SetupCheck) SetupCheck {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	out.Scope = SetupScope(strings.TrimSpace(string(in.Scope)))
	out.Reason = strings.TrimSpace(in.Reason)
	out.Error = strings.TrimSpace(in.Error)
	out.Root = strings.TrimSpace(in.Root)
	out.Details = cloneTrimmedStringMap(in.Details)
	out.Counts = maps.Clone(in.Counts)
	return out
}

// Check returns the first setup check with the requested name.
func (s SetupStatus) Check(name string) (SetupCheck, bool) {
	name = strings.TrimSpace(name)
	for _, check := range s.Checks {
		if strings.TrimSpace(check.Name) == name {
			return CloneSetupCheck(check), true
		}
	}
	return SetupCheck{}, false
}

func cloneTrimmedStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeBackendCandidates(values []Backend) []Backend {
	if len(values) == 0 {
		return nil
	}
	out := make([]Backend, 0, len(values))
	seen := map[Backend]struct{}{}
	for _, value := range values {
		backend := CanonicalBackend(value)
		if backend == "" || backend == BackendHost {
			continue
		}
		if _, ok := seen[backend]; ok {
			continue
		}
		seen[backend] = struct{}{}
		out = append(out, backend)
	}
	return out
}

// CloneSessionRef returns one normalized copy of one session ref.
func CloneSessionRef(in SessionRef) SessionRef {
	return SessionRef{
		Backend:   Backend(strings.TrimSpace(string(in.Backend))),
		SessionID: strings.TrimSpace(in.SessionID),
	}
}

// CloneTerminalRef returns one normalized copy of one terminal ref.
func CloneTerminalRef(in TerminalRef) TerminalRef {
	return TerminalRef{
		Backend:    Backend(strings.TrimSpace(string(in.Backend))),
		SessionID:  strings.TrimSpace(in.SessionID),
		TerminalID: strings.TrimSpace(in.TerminalID),
	}
}

// CloneSessionStatus returns one normalized copy of one session status.
func CloneSessionStatus(in SessionStatus) SessionStatus {
	out := in
	out.SessionRef = CloneSessionRef(in.SessionRef)
	out.Terminal = CloneTerminalRef(in.Terminal)
	return out
}

// NormalizeOutputCursor clamps negative offsets to the beginning of their
// respective streams.
func NormalizeOutputCursor(in OutputCursor) OutputCursor {
	if in.Stdout < 0 {
		in.Stdout = 0
	}
	if in.Stderr < 0 {
		in.Stderr = 0
	}
	return in
}

// CloneOutputObservation returns one normalized copy of an output observation.
func CloneOutputObservation(in OutputObservation) OutputObservation {
	in.Cursor = NormalizeOutputCursor(in.Cursor)
	in.Status = CloneSessionStatus(in.Status)
	return in
}

// ClonePathRules returns one normalized path-rule slice copy.
func ClonePathRules(in []PathRule) []PathRule {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	for i := range out {
		out[i].Path = strings.TrimSpace(out[i].Path)
		out[i].Access = PathAccess(strings.TrimSpace(string(out[i].Access)))
	}
	return out
}

// NormalizeConstraints returns one normalized copy of one backend-neutral
// sandbox constraint set.
func NormalizeConstraints(in Constraints) Constraints {
	out := in
	out.Route = Route(strings.TrimSpace(string(in.Route)))
	out.Backend = Backend(strings.TrimSpace(string(in.Backend)))
	out.Permission = Permission(strings.TrimSpace(string(in.Permission)))
	out.Isolation = Isolation(strings.TrimSpace(string(in.Isolation)))
	out.Network = Network(strings.TrimSpace(string(in.Network)))
	out.PathRules = ClonePathRules(in.PathRules)
	return out
}

// ConstraintsRequestExplicitHost reports whether constraints intentionally ask
// to leave sandbox isolation and execute on the host.
func ConstraintsRequestExplicitHost(in Constraints) bool {
	constraints := NormalizeConstraints(in)
	return constraints.Backend == BackendHost ||
		constraints.Route == RouteHost ||
		constraints.Permission == PermissionFullAccess
}

// DescriptorImpliesHostExecution reports whether a backend descriptor indicates
// commands execute on the host by default.
func DescriptorImpliesHostExecution(in Descriptor) bool {
	desc := CloneDescriptor(in)
	return desc.Backend == BackendHost || ConstraintsRequestExplicitHost(desc.DefaultConstraints)
}

// CloneDescriptor returns one normalized descriptor copy.
func CloneDescriptor(in Descriptor) Descriptor {
	out := in
	out.Backend = Backend(strings.TrimSpace(string(in.Backend)))
	out.Isolation = Isolation(strings.TrimSpace(string(in.Isolation)))
	out.DefaultConstraints = NormalizeConstraints(in.DefaultConstraints)
	return out
}
