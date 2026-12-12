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
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/sandboxrouter"
)

type sandboxLifecycleRuntimeFactory func(sandbox.Config, sandbox.Runtime) (sandbox.LifecycleTarget, error)

// runSandboxLifecycleCommand fixes the revision before choosing a target.
// No configuration lock spans the action. Only failures before the external
// effect are safe to report as a rejection.
func (s *controlCommandBackend) runSandboxLifecycleCommand(ctx context.Context, action appserver.Action, expected *uint64) (appserver.CommandResult, error) {
	ctx = contextOrBackground(ctx)
	doc, err := s.composition.authorities.store.LoadForUpdate(ctx, expected)
	result := configurationCommandResult(doc.ConfigurationRevision)
	if err != nil {
		return result, classifyConfigurationPreEffectError(err)
	}
	target, err := s.selectSandboxLifecycleTarget(doc, nil)
	if err != nil || target.NoOp {
		return result, classifyConfigurationPreEffectError(err)
	}
	if err := ctx.Err(); err != nil {
		closeErr := target.Close()
		if closeErr != nil && action != appserver.ActionSandboxRefresh {
			return result, classifyConfigurationEffectError(errors.Join(err, closeErr))
		}
		return result, classifyConfigurationPreEffectError(errors.Join(err, closeErr))
	}
	switch action {
	case appserver.ActionSandboxPrepare:
		err = sandbox.PrepareRuntime(ctx, target.Runtime)
	case appserver.ActionSandboxReset:
		err = sandbox.ResetRuntime(ctx, target.Runtime)
	case appserver.ActionSandboxRefresh:
		refresher, ok := target.Runtime.(sandbox.RefreshableRuntime)
		if !ok {
			return result, classifyConfigurationPreEffectError(target.Close())
		}
		err = refresher.Refresh(ctx)
	}
	closeErr := target.Close()
	if action == appserver.ActionSandboxRefresh {
		s.logSandboxRefreshFailure(err, closeErr)
	}
	return result, classifyConfigurationEffectError(errors.Join(err, closeErr))
}

func (s *controlCommandBackend) selectSandboxLifecycleTarget(doc AppConfig, requested *session.WorkspaceRef) (sandbox.LifecycleTarget, error) {
	s.composition.mu.RLock()
	current := s.composition.exec
	workspaceCWD := s.composition.workspace.CWD
	s.composition.mu.RUnlock()
	if current == nil {
		return sandbox.LifecycleTarget{}, fmt.Errorf("gatewayapp: sandbox runtime is unavailable")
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
		if !s.canRepairSandboxWorkspace(doc, workspace) {
			return sandbox.LifecycleTarget{}, errorcode.New(errorcode.PermissionDenied, "gatewayapp: sandbox repair requires a trusted workspace")
		}
		workspaceCWD = workspace.CWD
		current = nil // Explicit workspace addresses use the current Host configuration.
	}
	override := s.composition.runtimeProcessSnapshot().sandboxOverride
	config := sandboxpolicy.MergeConfig(doc.Sandbox, override)
	if current == nil && sandbox.CanonicalBackend(sandbox.Backend(config.RequestedType)) == "" {
		route, err := sandboxrouter.Current("")
		if err != nil {
			return sandbox.LifecycleTarget{}, err
		}
		config.RequestedType = string(route.Backend)
	}
	authorities := &s.composition.authorities
	port := sandboxConfigToPort(config, workspaceCWD, authorities.storeDir, authorities.sandboxHostAuthorityDir)
	if sandbox.CanonicalBackend(port.RequestedBackend) == sandbox.BackendHost {
		return sandbox.LifecycleTarget{Config: port, NoOp: true}, nil
	}
	factory := s.sandboxLifecycleFactory
	if factory == nil {
		factory = sandbox.LifecycleTargetFor
	}
	target, err := factory(port, current)
	if err != nil {
		return sandbox.LifecycleTarget{}, err
	}
	if !target.NoOp && target.Runtime == nil {
		return sandbox.LifecycleTarget{}, fmt.Errorf("gatewayapp: sandbox lifecycle runtime factory returned nil runtime")
	}
	return target, nil
}

func sandboxConfigToPort(cfg SandboxConfig, workspaceCWD string, storeDir string, authorityDir string) sandbox.Config {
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
