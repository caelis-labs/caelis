//go:build windows

package windows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/capability"
)

var errSandboxCacheProvenance = errors.New("sandbox cache has no exact ACL receipt provenance")

func (r *runtime) workspaceSetupCheck() (check sandbox.SetupCheck) {
	check = sandbox.SetupCheck{
		Name:     "workspace",
		Scope:    sandbox.SetupScopeWorkspace,
		Required: false,
	}
	lastErr, lastErrAt, needsElevation := r.workspaceSetupError()
	defer func() {
		// A different runtime can complete the repair for this workspace.
		if lastErr == "" || (check.Current && check.UpdatedAt.After(lastErrAt)) {
			return
		}
		check.Current = false
		check.Required = true
		check.Error = lastErr
		check.Reason = "workspace ACL repair failed; explicit user repair is required"
		if check.Details == nil {
			check.Details = map[string]string{}
		}
		if needsElevation {
			check.Details["recovery_requires_elevation"] = "true"
			check.Details["manual_fix_hint"] = "run `/doctor` in TUI or `caelis doctor`"
		}
	}()
	manifest, manifestErr := r.readManifest()
	if manifestErr == nil && manifest.Version == workspaceManifestVersion && manifest.Phase == manifestPhasePrepared {
		check.Root = r.cfg.CWD
		check.Required = true
		check.UpdatedAt = manifest.UpdatedAt
		check.Reason = "workspace ACL preparation is incomplete"
		return check
	}
	policy, err := r.inspectPolicyForRequest(sandbox.CommandRequest{Dir: r.cfg.CWD, Constraints: r.Describe().DefaultConstraints})
	if errors.Is(err, errNoWritableRoot) && os.IsNotExist(manifestErr) {
		// Reading status must not create the private scratch directory for a
		// read-only workspace. The first authorized use prepares it.
		scratch := r.sandboxEnvRoot(r.cfg.CWD)
		if scratch != "" && unsafeWritableRootReasonForCurrentUser(scratch) == "" {
			if _, statErr := os.Lstat(scratch); os.IsNotExist(statErr) {
				check.Root = r.cfg.CWD
				check.Reason = "sandbox scratch directory will be prepared on first use"
				return check
			}
		}
	}
	if err != nil {
		check.Reason = err.Error()
		return check
	}
	check.Root = policy.WorkspaceRoot
	check.Details = map[string]string{"policy_hash": policy.PolicyHash}
	refreshRunning, refreshErr, refreshAt, cacheCleanupAt, cacheBytes := r.refreshSnapshot()
	check.Details["refresh_state"] = "idle"
	if refreshRunning {
		check.Details["refresh_state"] = "running"
	}
	if refreshErr != "" {
		check.Details["refresh_error"] = refreshErr
	}
	if !refreshAt.IsZero() {
		check.Details["last_refresh_at"] = refreshAt.Format(time.RFC3339)
	}
	if !cacheCleanupAt.IsZero() {
		check.Details["last_cache_cleanup_at"] = cacheCleanupAt.Format(time.RFC3339)
	}
	if cacheBytes > 0 {
		check.Details["sandbox_cache_bytes"] = fmt.Sprint(cacheBytes)
	}
	check.Counts = map[string]int{
		"write_roots": len(policy.WriteRoots),
		"deny_write":  len(policy.DenyWritePaths),
	}
	if manifestErr != nil {
		check.Reason = "workspace ACL manifest will be prepared lazily"
		return check
	}
	check.Current = manifestFresh(manifest, policy)
	var externalDenies []string
	for _, managed := range manifest.ManagedReceipts {
		if managed.Applied && managed.Receipt.PriorOwnedDeny != nil {
			externalDenies = append(externalDenies, managed.Path)
		}
	}
	if len(externalDenies) != 0 {
		check.Counts["historical_denies_preserved"] = len(externalDenies)
		check.Details["historical_denies_preserved"] = strings.Join(externalDenies, "\n")
	}
	check.UpdatedAt = manifest.UpdatedAt
	if !check.Current {
		check.Reason = "workspace ACL manifest is stale and will be repaired lazily"
	}
	return check
}

func (r *runtime) recordWorkspaceSetupError(err error) {
	if r == nil || err == nil {
		return
	}
	r.setupMu.Lock()
	defer r.setupMu.Unlock()
	r.lastWorkspaceSetupError = strings.TrimSpace(err.Error())
	r.lastWorkspaceSetupErrorAt = time.Now().UTC()
	r.workspaceSetupNeedsElevation = requiresElevatedACLRepair(err)
}

func (r *runtime) clearWorkspaceSetupError() {
	if r == nil {
		return
	}
	r.setupMu.Lock()
	defer r.setupMu.Unlock()
	r.lastWorkspaceSetupError = ""
	r.lastWorkspaceSetupErrorAt = time.Time{}
	r.workspaceSetupNeedsElevation = false
}

func (r *runtime) workspaceSetupError() (string, time.Time, bool) {
	if r == nil {
		return "", time.Time{}, false
	}
	r.setupMu.RLock()
	defer r.setupMu.RUnlock()
	return r.lastWorkspaceSetupError, r.lastWorkspaceSetupErrorAt, r.workspaceSetupNeedsElevation
}

func (r *runtime) workspaceCleanupPaths() []string {
	return capability.DedupePaths([]string{
		filepath.Dir(r.manifestPath()),
		r.sandboxEnvRoot(r.cfg.CWD),
		r.legacyWorkspaceSandboxEnvRoot(),
	})
}

func (r *runtime) sandboxStateDir() string {
	return filepath.Join(r.stateRoot, ".sandbox")
}

func (r *runtime) capabilityStorePath() string {
	return filepath.Join(r.sandboxStateDir(), "cap_sids.json")
}

func (r *runtime) manifestPath() string {
	return r.manifestPathForWorkspace(r.cfg.CWD)
}

func (r *runtime) manifestPathForWorkspace(workspaceRoot string) string {
	return filepath.Join(r.workspaceManifestBase(), workspaceStateID(workspaceRoot), "workspace_write_manifest.json")
}

func (r *runtime) workspaceManifestBase() string {
	return filepath.Join(r.sandboxStateDir(), "workspaces")
}

func (r *runtime) legacyManifestPath() string {
	return filepath.Join(r.sandboxStateDir(), "workspace_write_manifest.json")
}

func workspaceStateID(workspaceRoot string) string {
	workspace := capability.NormalizePath(workspaceRoot)
	if workspace == "" {
		return "unknown"
	}
	sum := sha256.Sum256([]byte(capability.PathKey(workspace)))
	return hex.EncodeToString(sum[:])[:16]
}

func (r *runtime) sandboxEnvBase() string {
	return filepath.Join(r.sandboxStateDir(), "env")
}

func (r *runtime) sandboxEnvRoot(workspaceRoot string) string {
	if r.cfg.ResourceLimits != nil {
		return filepath.Join(r.cfg.ResourceLimits.WritePaths[0], ".sandbox-env")
	}
	workspace := capability.NormalizePath(workspaceRoot)
	if workspace == "" {
		workspace = capability.NormalizePath(r.cfg.CWD)
	}
	if workspace == "" {
		return ""
	}
	return filepath.Join(r.sandboxEnvBase(), workspaceStateID(workspace))
}

type sandboxEnvCacheEntry struct {
	path    string
	modTime time.Time
	size    int64
}

func (r *runtime) cleanupSandboxCaches(ctx context.Context, activeEnvRoot string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	base := r.sandboxEnvBase()
	entries, total, err := sandboxEnvCacheEntries(ctx, base)
	if err != nil {
		if os.IsNotExist(err) {
			r.recordCacheCleanup(time.Now().UTC(), 0)
			return nil
		}
		return err
	}
	now := time.Now().UTC()
	var errs []error
	removed := map[string]struct{}{}
	for _, entry := range entries {
		if capability.PathKey(entry.path) == capability.PathKey(activeEnvRoot) || r.stateCoordinator.protectsEnvRoot(entry.path) {
			continue
		}
		if now.Sub(entry.modTime) <= windowsCacheMaxAge {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		removedNow, err := r.stateCoordinator.withUnusedEnvRoot(entry.path, func() error {
			return r.retireAndRemoveSandboxEnv(ctx, entry.path)
		})
		if err != nil {
			if errors.Is(err, errSandboxCacheProvenance) || errors.Is(err, errSandboxStateBusy) {
				continue
			}
			errs = append(errs, fmt.Errorf("impl/sandbox/windows: clean sandbox cache %s: %w", entry.path, err))
			continue
		}
		if !removedNow {
			continue
		}
		total -= entry.size
		removed[capability.PathKey(entry.path)] = struct{}{}
	}
	if total > windowsCacheMaxBytes {
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].modTime.Before(entries[j].modTime)
		})
		for _, entry := range entries {
			if total <= windowsCacheMaxBytes {
				break
			}
			key := capability.PathKey(entry.path)
			if key == "" {
				continue
			}
			if key == capability.PathKey(activeEnvRoot) || r.stateCoordinator.protectsEnvRoot(entry.path) {
				continue
			}
			if _, ok := removed[key]; ok {
				continue
			}
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			removedNow, err := r.stateCoordinator.withUnusedEnvRoot(entry.path, func() error {
				return r.retireAndRemoveSandboxEnv(ctx, entry.path)
			})
			if err != nil {
				if errors.Is(err, errSandboxCacheProvenance) || errors.Is(err, errSandboxStateBusy) {
					continue
				}
				errs = append(errs, fmt.Errorf("impl/sandbox/windows: clean sandbox cache %s: %w", entry.path, err))
				continue
			}
			if !removedNow {
				continue
			}
			total -= entry.size
			removed[key] = struct{}{}
		}
	}
	if total < 0 {
		total = 0
	}
	r.recordCacheCleanup(now, total)
	return errors.Join(errs...)
}

func (r *runtime) retireAndRemoveSandboxEnv(ctx context.Context, envRoot string) error {
	envRoot = capability.NormalizePath(envRoot)
	base := capability.NormalizePath(r.sandboxEnvBase())
	if envRoot == "" || capability.PathKey(filepath.Dir(envRoot)) != capability.PathKey(base) {
		return fmt.Errorf("impl/sandbox/windows: refuse unscoped sandbox cache removal %s", envRoot)
	}
	return r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		if hostEnvironmentBusy(*ledger, envRoot) {
			return errSandboxStateBusy
		}
		manifestPath := filepath.Join(r.workspaceManifestBase(), filepath.Base(envRoot), "workspace_write_manifest.json")
		manifest, err := readWorkspaceManifest(manifestPath)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", errSandboxCacheProvenance, envRoot)
			}
			return fmt.Errorf("impl/sandbox/windows: read sandbox cache receipt manifest: %w", err)
		}
		if capability.PathKey(manifest.SandboxEnvRoot) != capability.PathKey(envRoot) {
			return fmt.Errorf("impl/sandbox/windows: sandbox cache receipt manifest does not own %s", envRoot)
		}
		if err := r.retireEnvironmentReceiptsTransaction(ctx, manifestPath, &manifest, envRoot, ledger); err != nil {
			return err
		}
		if err := os.RemoveAll(envRoot); err != nil {
			return err
		}
		return finalizeEnvironmentDeletion(manifestPath, &manifest)
	})
}

func sandboxEnvCacheEntries(ctx context.Context, base string) ([]sandboxEnvCacheEntry, int64, error) {
	base = capability.NormalizePath(base)
	if base == "" {
		return nil, 0, nil
	}
	items, err := os.ReadDir(base)
	if err != nil {
		return nil, 0, err
	}
	entries := make([]sandboxEnvCacheEntry, 0, len(items))
	var total int64
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, total, err
		}
		if !item.IsDir() {
			continue
		}
		path := filepath.Join(base, item.Name())
		info, err := item.Info()
		if err != nil {
			return nil, total, err
		}
		size, err := directorySize(ctx, path)
		if err != nil {
			return nil, total, err
		}
		entries = append(entries, sandboxEnvCacheEntry{path: path, modTime: info.ModTime(), size: size})
		total += size
	}
	return entries, total, nil
}

func directorySize(ctx context.Context, root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (r *runtime) recordCacheCleanup(at time.Time, bytes int64) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	r.lastCacheCleanupAt = at
	r.lastCacheBytes = bytes
}

func (r *runtime) legacyWorkspaceSandboxEnvRoot() string {
	workspace := capability.NormalizePath(r.cfg.CWD)
	if workspace == "" {
		return ""
	}
	return filepath.Join(workspace, ".caelis-sandbox")
}
