//go:build windows

package windows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/capability"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/win32"
	"golang.org/x/sys/windows"
)

func (r *runtime) Status() sandbox.Status {
	check := r.workspaceSetupCheck()
	status := sandbox.Status{
		RequestedBackend: sandbox.BackendWindows,
		ResolvedBackend:  sandbox.BackendWindows,
		Setup: sandbox.SetupStatus{
			Required: check.Required,
			Error:    strings.TrimSpace(check.Error),
			Checks:   []sandbox.SetupCheck{check},
		},
	}
	status.Setup.Details = map[string]string{
		"backend": "windows-restricted-token",
	}
	return sandbox.CloneStatus(status)
}

func (r *runtime) SelectionStatus() sandbox.Status {
	return sandbox.Status{
		RequestedBackend: sandbox.BackendWindows,
		ResolvedBackend:  sandbox.BackendWindows,
	}
}

func (r *runtime) Prepare(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	releaseUse, err := r.beginRuntimeUse()
	if err != nil {
		return fmt.Errorf("impl/sandbox/windows: prepare sandbox: %w", err)
	}
	defer releaseUse()
	_, err = r.prepareUsingCoordinator(ctx)
	return err
}

func requiresElevatedACLRepair(err error) bool {
	var accessErr *acl.DACLWriteAccessError
	return errors.As(err, &accessErr) && (errors.Is(accessErr.Err, syscall.ERROR_ACCESS_DENIED) || errors.Is(accessErr.Err, windows.STATUS_ACCESS_DENIED))
}

func (r *runtime) prepareUsingCoordinator(ctx context.Context) (workspacePolicy, error) {
	return r.ensureForRequestMode(ctx, sandbox.CommandRequest{
		Dir: r.cfg.CWD,
		Constraints: sandbox.Constraints{
			Route:      sandbox.RouteSandbox,
			Backend:    sandbox.BackendWindows,
			Permission: sandbox.PermissionWorkspaceWrite,
			Network:    sandbox.NetworkEnabled,
		},
	}, ensureModeBackgroundRefresh)
}

func (r *runtime) Repair(ctx context.Context) error {
	_, err := r.RepairAndVerify(ctx)
	return err
}

func (r *runtime) RepairAndVerify(ctx context.Context) (sandbox.RepairVerification, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	releaseUse, err := r.beginRuntimeUse()
	if err != nil {
		return sandbox.RepairVerification{}, fmt.Errorf("impl/sandbox/windows: repair sandbox: %w", err)
	}
	keepUse := false
	defer func() {
		if !keepUse {
			releaseUse()
		}
	}()
	policy, err := r.prepareUsingCoordinator(ctx)
	if requiresElevatedACLRepair(err) {
		if repairErr := r.runElevatedRepair(ctx); repairErr != nil {
			r.recordWorkspaceSetupError(errors.Join(err, repairErr))
			return sandbox.RepairVerification{}, repairErr
		}
		policy, err = r.prepareUsingCoordinator(ctx)
	}
	if err != nil {
		return sandbox.RepairVerification{}, err
	}
	dir, scope := repairProbeDirectory(policy.CommandDir, policy.SandboxEnvRoot, policy.WriteRoots, policy.DenyWritePaths)
	keepUse, err = verifyRepairProbe(ctx, policy, dir, releaseUse)
	if err != nil {
		return sandbox.RepairVerification{}, fmt.Errorf("impl/sandbox/windows: ACL repair succeeded but sandbox %s create/read/delete verification failed in %q: %w", scope, dir, err)
	}
	return sandbox.RepairVerification{Scope: scope, Path: dir}, nil
}

func repairProbeDirectory(cwd, envRoot string, writeRoots, denyWrite []string) (string, string) {
	for _, path := range denyWrite {
		if capability.IsPathUnder(cwd, path) {
			return sandboxTempRoot(envRoot), "scratch"
		}
	}
	for _, path := range writeRoots {
		if capability.IsPathUnder(cwd, path) {
			return cwd, "workspace"
		}
	}
	return sandboxTempRoot(envRoot), "scratch"
}

// CreateNew and DeleteOnClose operate on the same handle, even on cancellation.
// No project paths are interpreted as command text or used for executable lookup.
const repairProbeScript = `
$ErrorActionPreference = 'Stop'
$p = $env:CAELIS_PROBE_FILE
$f = [IO.FileStream]::new([string]$p, [IO.FileMode]::CreateNew, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None, [int]4096, [IO.FileOptions]::DeleteOnClose)
try {
    $f.WriteByte(73)
    $f.Flush()
    $f.Position = 0
    if ($f.ReadByte() -ne 73) { throw 'probe read mismatch' }
} finally { $f.Dispose() }
if ([IO.File]::Exists($p)) { throw 'probe file still exists' }
`

func verifyRepairProbe(ctx context.Context, policy workspacePolicy, dir string, releaseUse func()) (bool, error) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return false, err
	}
	name, err := newID(".caelis-repair-probe")
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, windowsPreflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(systemDir, `WindowsPowerShell\v1.0\powershell.exe`), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", repairProbeScript)
	cmd.Dir = systemDir
	cmd.Env = []string{"SystemRoot=" + filepath.Dir(systemDir), "TEMP=" + sandboxTempRoot(policy.SandboxEnvRoot), "CAELIS_PROBE_FILE=" + filepath.Join(dir, name)}
	token, err := win32.RestrictedCurrentProcessTokenWithSIDs(policy.CapabilitySIDs)
	if err != nil {
		return false, err
	}
	var stderr bytes.Buffer
	code, err, keepUse := runAtomicJobProcess(ctx, cmd, token, nil, io.Discard, &stderr, releaseUse, true)
	if err != nil || code != 0 {
		return keepUse, errors.Join(err, fmt.Errorf("probe exit %d: %s", code, strings.TrimSpace(stderr.String())))
	}
	return keepUse, nil
}

func (r *runtime) Preflight(ctx context.Context, opts sandbox.PreflightOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !opts.AllowNonElevatedRepair {
		return nil
	}
	refreshCtx, cancel := context.WithTimeout(ctx, windowsPreflightTimeout)
	defer cancel()
	return r.Refresh(refreshCtx)
}

func (r *runtime) Refresh(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, started := r.beginRefresh(ctx)
	if !started {
		return nil
	}
	releaseUse, err := r.beginRuntimeUse()
	if err != nil {
		r.finishRefresh(err)
		return fmt.Errorf("impl/sandbox/windows: refresh sandbox: %w", err)
	}
	err = r.refreshForRequest(ctx, sandbox.CommandRequest{
		Dir: r.cfg.CWD,
		Constraints: sandbox.Constraints{
			Route:      sandbox.RouteSandbox,
			Backend:    sandbox.BackendWindows,
			Permission: sandbox.PermissionWorkspaceWrite,
			Network:    sandbox.NetworkEnabled,
		},
	})
	releaseUse()
	r.finishRefresh(err)
	return err
}

func (r *runtime) RecoverPending(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	manifest, err := r.readManifest()
	if err == nil && manifest.Version == workspaceManifestVersion && manifest.Phase == manifestPhasePrepared {
		r.startBackgroundRefresh(ctx, sandbox.CommandRequest{
			Dir:         r.cfg.CWD,
			Constraints: r.Describe().DefaultConstraints,
		})
	}
}

func (r *runtime) startBackgroundRefresh(ctx context.Context, req sandbox.CommandRequest) {
	// Explicit roots are complete at foreground admission. They have no shared
	// cache to refresh, and their owner may remove them immediately after Close.
	if r == nil || r.cfg.ResourceLimits != nil {
		return
	}
	ctx, started := r.beginRefresh(ctx)
	if !started {
		return
	}
	go func() {
		refreshCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := refreshCtx.Err(); err != nil {
			r.finishRefresh(err)
			return
		}
		releaseUse, err := r.beginRuntimeUse()
		if err != nil {
			r.finishRefresh(err)
			return
		}
		err = r.refreshForRequest(refreshCtx, req)
		releaseUse()
		r.finishRefresh(err)
	}()
}

func (r *runtime) refreshForRequest(ctx context.Context, req sandbox.CommandRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	policy, err := r.policyForRequest(req)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.sandboxStateDir(), 0o700); err != nil {
		return err
	}
	if !r.stateCoordinator.aclMu.TryLock() {
		return r.cleanupSandboxCaches(ctx, policy.SandboxEnvRoot)
	}
	aclErr := func() error {
		defer r.stateCoordinator.aclMu.Unlock()
		if err := r.refreshACLStateLocked(ctx, policy); err != nil {
			if ctx.Err() == nil {
				r.recordWorkspaceSetupError(err)
			}
			return err
		}
		r.clearWorkspaceSetupError()
		return nil
	}()
	cacheErr := r.cleanupSandboxCaches(ctx, policy.SandboxEnvRoot)
	return errors.Join(aclErr, cacheErr)
}

func (r *runtime) refreshACLStateLocked(ctx context.Context, policy workspacePolicy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.migrateLegacyManifestLocked(); err != nil {
		return err
	}
	return r.activateReceiptPolicyLocked(ctx, policy, r.stateCoordinator.canPruneACLs())
}

func (r *runtime) Reset(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	finishReset, err := r.stateCoordinator.beginReset()
	if err != nil {
		return fmt.Errorf("impl/sandbox/windows: reset sandbox: %w", err)
	}
	defer finishReset()
	r.stateCoordinator.aclMu.Lock()
	defer r.stateCoordinator.aclMu.Unlock()
	paths := r.workspaceCleanupPaths()
	var errs []error
	if err := r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		if r.hostResetBusy(*ledger) {
			return errSandboxStateBusy
		}
		if err := r.resetWorkspaceReceiptsTransaction(ctx, ledger); err != nil {
			return fmt.Errorf("impl/sandbox/windows: clean exact workspace ACL receipts: %w", err)
		}
		for _, path := range paths {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := os.RemoveAll(path); err != nil {
				errs = append(errs, fmt.Errorf("remove sandbox state path %s: %w", path, err))
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(errs) > 0 {
		return fmt.Errorf("impl/sandbox/windows: clean sandbox state: %w", errors.Join(errs...))
	}

	return nil
}

func (r *runtime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		// Join refresh before releasing Runtime ownership. A completed command
		// must not leave refresh writes racing its owner's StateDir cleanup.
		r.stopRefresh()
		r.mu.RLock()
		sessions := make([]*windowsSession, 0, len(r.sessions))
		for _, session := range r.sessions {
			sessions = append(sessions, session)
		}
		r.mu.RUnlock()
		for _, session := range sessions {
			_ = session.Terminate(context.Background())
		}
		r.closeErr = r.closeHostRuntime()
		r.stateCoordinator.unregisterRuntime(r.registeredEnvRoot)
	})
	return r.closeErr
}
