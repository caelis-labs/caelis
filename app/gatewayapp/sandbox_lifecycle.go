package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/sandboxpolicy"
	"github.com/caelis-labs/caelis/control/workspacetrust"
	"github.com/caelis-labs/caelis/internal/sandboxrouter"
)

type sandboxLifecycleAction = sandbox.LifecycleAction

type sandboxLifecycleRuntimeFactory func(sandbox.Config, sandbox.Runtime) (sandbox.LifecycleTarget, error)

type sandboxLifecycleSnapshot struct {
	exec                    sandbox.Runtime
	workspaceCWD            string
	storeDir                string
	sandboxHostAuthorityDir string
}

type sandboxLifecycleCommand struct {
	action    sandboxLifecycleAction
	refresh   bool
	workspace *session.WorkspaceRef
}

// runSandboxLifecycleCommand fixes the canonical revision before selecting a
// disposable lifecycle target. It never holds the configuration write boundary
// or mutates an activated Session Runtime across the external setup effect.
// The bool reports whether an effect was invoked (or cleanup became uncertain).
func (s *controlCommandBackend) runSandboxLifecycleCommand(
	ctx context.Context,
	command sandboxLifecycleCommand,
	expected *uint64,
) (SandboxStatus, uint64, bool, error) {
	if s == nil {
		return SandboxStatus{}, 0, false, errorcode.New(errorcode.Unavailable, "gatewayapp: stack is unavailable")
	}
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return SandboxStatus{}, 0, false, err
	}
	doc, err := s.loadSandboxConfigDocument(ctx, expected)
	if err != nil {
		return SandboxStatus{}, doc.ConfigurationRevision, false, err
	}
	target, err := s.selectSandboxLifecycleTarget(doc, command.workspace)
	if err != nil {
		return SandboxStatus{}, doc.ConfigurationRevision, false, err
	}
	if command.refresh {
		if target.NoOp {
			return s.sandboxLifecycleStatus(target), doc.ConfigurationRevision, false, nil
		}
		refresher, ok := target.Runtime.(sandbox.RefreshableRuntime)
		if !ok {
			status := s.sandboxLifecycleStatus(target)
			return status, doc.ConfigurationRevision, false, target.Close()
		}
		if err := ctx.Err(); err != nil {
			return SandboxStatus{}, doc.ConfigurationRevision, false, errors.Join(err, target.Close())
		}
		effectErr := refresher.Refresh(ctx)
		status := s.sandboxLifecycleStatus(target)
		closeErr := target.Close()
		s.logSandboxRefreshFailure(effectErr, closeErr)
		return status, doc.ConfigurationRevision, true, errors.Join(effectErr, closeErr)
	}
	if target.NoOp {
		return s.sandboxLifecycleStatus(target), doc.ConfigurationRevision, false, nil
	}
	if err := ctx.Err(); err != nil {
		closeErr := target.Close()
		return SandboxStatus{}, doc.ConfigurationRevision, closeErr != nil, errors.Join(err, closeErr)
	}
	effectErr := command.action(ctx, target.Runtime)
	status := s.sandboxLifecycleStatus(target)
	closeErr := target.Close()
	return status, doc.ConfigurationRevision, true, errors.Join(effectErr, closeErr)
}

func (s *controlCommandBackend) selectSandboxLifecycleTarget(doc AppConfig, requested *session.WorkspaceRef) (sandbox.LifecycleTarget, error) {
	snapshot, err := s.sandboxLifecycleSnapshot()
	if err != nil {
		return sandbox.LifecycleTarget{}, err
	}
	if requested != nil {
		if !filepath.IsAbs(requested.CWD) || requested.Key == "" {
			return sandbox.LifecycleTarget{}, errorcode.New(errorcode.InvalidArgument, "gatewayapp: absolute repair workspace and key are required")
		}
		resolver := WorkspaceReadService{composition: s.composition, registry: s.runtimeRegistry()}
		workspace, err := resolver.Resolve(*requested)
		if err != nil {
			return sandbox.LifecycleTarget{}, err
		}
		if !sameWorkspaceCWD(workspace.CWD, snapshot.workspaceCWD) {
			if workspacetrust.Lookup(doc.WorkspaceTrust, workspace.CWD) != workspacetrust.Trusted {
				return sandbox.LifecycleTarget{}, errorcode.New(errorcode.PermissionDenied, "gatewayapp: sandbox repair requires a trusted workspace")
			}
			snapshot.workspaceCWD = workspace.CWD
			snapshot.exec = nil // The running sandbox belongs to the Host startup workspace.
		}
	}
	override := s.composition.runtimeProcessSnapshot().sandboxOverride
	config := mergeSandboxConfig(doc.Sandbox, override)
	if snapshot.exec == nil && sandbox.CanonicalBackend(sandbox.Backend(config.RequestedType)) == "" {
		route, err := sandboxrouter.Current("")
		if err != nil {
			return sandbox.LifecycleTarget{}, err
		}
		config.RequestedType = string(route.Backend)
	}
	if isHostSandboxBackend(config.RequestedType) {
		cfg := sandboxConfigToPort(config, snapshot.workspaceCWD, snapshot.storeDir)
		return sandbox.LifecycleTarget{Config: cfg, NoOp: true}, nil
	}
	target, err := s.sandboxLifecycleRuntime(config, snapshot.exec, snapshot.workspaceCWD, snapshot.storeDir)
	if err != nil {
		return sandbox.LifecycleTarget{}, err
	}
	if target.NoOp {
		return target, nil
	}
	if target.Runtime == nil {
		return sandbox.LifecycleTarget{}, fmt.Errorf("gatewayapp: sandbox lifecycle runtime factory returned nil runtime")
	}
	return target, nil
}

func (s *controlCommandBackend) sandboxLifecycleSnapshot() (sandboxLifecycleSnapshot, error) {
	if s == nil {
		return sandboxLifecycleSnapshot{}, fmt.Errorf("gatewayapp: stack is unavailable")
	}
	s.composition.mu.RLock()
	defer s.composition.mu.RUnlock()
	if s.composition.exec == nil {
		return sandboxLifecycleSnapshot{}, fmt.Errorf("gatewayapp: sandbox runtime is unavailable")
	}
	return sandboxLifecycleSnapshot{
		exec:                    s.composition.exec,
		workspaceCWD:            s.composition.workspace.CWD,
		storeDir:                s.composition.authorities.storeDir,
		sandboxHostAuthorityDir: s.composition.authorities.sandboxHostAuthorityDir,
	}, nil
}

func (s *controlCommandBackend) sandboxLifecycleStatus(target sandbox.LifecycleTarget) SandboxStatus {
	if target.Current {
		return s.composition.SandboxStatus()
	}
	return sandboxStatusFromRuntime(sandboxConfigFromPort(target.Config), target.Runtime)
}

func prepareSandboxRuntime(ctx context.Context, runtime sandbox.Runtime) error {
	return sandbox.PrepareRuntime(ctx, runtime)
}

func repairSandboxRuntime(ctx context.Context, runtime sandbox.Runtime) error {
	return sandbox.RepairRuntime(ctx, runtime)
}

func resetSandboxRuntime(ctx context.Context, runtime sandbox.Runtime) error {
	return sandbox.ResetRuntime(ctx, runtime)
}

func isHostSandboxBackend(backend string) bool {
	return sandbox.CanonicalBackend(sandbox.Backend(backend)) == sandbox.BackendHost
}

func (s *controlCommandBackend) sandboxLifecycleRuntime(cfg SandboxConfig, current sandbox.Runtime, workspaceCWD string, storeDir string) (sandbox.LifecycleTarget, error) {
	authorityDir := ""
	if s != nil && s.composition != nil {
		authorityDir = s.composition.authorities.sandboxHostAuthorityDir
	}
	portCfg := sandboxConfigToPortWithAuthority(cfg, workspaceCWD, storeDir, authorityDir)
	if s != nil && s.sandboxLifecycleFactory != nil {
		return s.sandboxLifecycleFactory(portCfg, current)
	}
	return sandbox.LifecycleTargetFor(portCfg, current)
}

func sandboxConfigToPort(cfg SandboxConfig, workspaceCWD string, storeDir string) sandbox.Config {
	return sandboxConfigToPortWithAuthority(cfg, workspaceCWD, storeDir, "")
}

func sandboxConfigToPortWithAuthority(cfg SandboxConfig, workspaceCWD string, storeDir string, authorityDir string) sandbox.Config {
	cfg = sandboxpolicy.EffectiveConfig(workspaceCWD, cfg)
	return sandbox.Config{
		CWD:              workspaceCWD,
		RequestedBackend: sandbox.Backend(cfg.RequestedType),
		HelperPath:       cfg.HelperPath,
		StateDir:         storeDir,
		HostAuthorityDir: authorityDir,
		WritableRoots:    append([]string(nil), cfg.WritableRoots...),
		ReadOnlySubpaths: append([]string(nil), cfg.ReadOnlySubpaths...),
	}
}

func sandboxConfigFromPort(cfg sandbox.Config) SandboxConfig {
	return SandboxConfig{
		RequestedType:    string(cfg.RequestedBackend),
		HelperPath:       cfg.HelperPath,
		WritableRoots:    append([]string(nil), cfg.WritableRoots...),
		ReadOnlySubpaths: append([]string(nil), cfg.ReadOnlySubpaths...),
	}
}

// logSandboxRefreshFailure records the raw refresh and close errors on the
// Host diagnostics logger. The caller still returns those errors so Control
// keeps OutcomeUnknown for an unproven effect.
func (s *controlCommandBackend) logSandboxRefreshFailure(refreshErr, closeErr error) {
	if refreshErr == context.Canceled { //nolint:errorlint // Joined cancellation may also carry an ACL or cache failure.
		refreshErr = nil
	}
	err := errors.Join(refreshErr, closeErr)
	if err == nil || s.composition.authorities.diagnostics == nil {
		return
	}
	s.composition.authorities.diagnostics.Warn(
		"Windows sandbox refresh failed",
		"component", "sandbox",
		"operation", "refresh",
		"error", err,
	)
}
