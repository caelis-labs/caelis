//go:build windows

package windows

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
)

func TestWindowsLinkedWorktreePointerReceipt(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "worktree")
	gitDir := filepath.Join(root, "repo", ".git", "worktrees", "test")
	for _, dir := range []string{workspace, gitDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const pointer = "gitdir: ../repo/.git/worktrees/test\n"
	path := filepath.Join(workspace, ".git")
	if err := os.WriteFile(path, []byte(pointer), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := sandbox.Config{
		CWD:              workspace,
		StateDir:         t.TempDir(),
		HostAuthorityDir: t.TempDir(),
		WritableRoots:    []string{workspace},
	}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := first.(*runtime).Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	second, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	r := second.(*runtime)
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	manifest, err := r.readManifest()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := r.inspectPolicyForRequest(sandbox.CommandRequest{Dir: workspace})
	if err != nil {
		t.Fatal(err)
	}
	entry := acl.Entry{Principal: policy.sidForWriteRoot(workspace), Mode: acl.Deny, Rights: acl.Write, Inherit: true}
	index := receiptIndex(manifest.ManagedReceipts, receiptEffectKey(path, entry))
	if manifest.Phase != manifestPhaseActive || index < 0 {
		t.Fatalf("expected active manifest with a pointer receipt, got %s at index %d", manifest.Phase, index)
	}
	managed := manifest.ManagedReceipts[index]
	if !managed.Applied || managed.Entry.Inherit || !managed.Receipt.Owned || !managed.Receipt.NonInheritingFile || managed.Receipt.RawACE[1] != 0 {
		t.Fatalf("expected an applied flag-free owned deny under the existing policy key, got %+v", managed)
	}
	ledger, err := r.readHostReceiptLedger()
	if err != nil {
		t.Fatal(err)
	}
	index = hostReceiptIndex(ledger, path, entry)
	if index < 0 || ledger.Effects[index].Entry.Inherit || len(ledger.Effects[index].References) != 2 || !sameACEReceipt(managed.Receipt, ledger.Effects[index].Receipt) {
		t.Fatal("both Stores must reference the same canonical file receipt")
	}
	result, err := r.Run(t.Context(), sandbox.CommandRequest{
		Command: `$ErrorActionPreference = 'Stop'
$git = Join-Path (Get-Location).Path '.git'
$probe = Join-Path (Get-Location).Path 'probe.txt'
$pointer = [IO.File]::ReadAllText($git)
if ($pointer -notlike 'gitdir:*') { throw 'git pointer read failed' }
try { [IO.File]::AppendAllText($git, 'changed') } catch {
    if ($_.Exception.GetBaseException() -isnot [UnauthorizedAccessException]) { throw }
    'git-pointer-write-denied'
}
[IO.File]::WriteAllText($probe, 'workspace-ok')
if ([IO.File]::ReadAllText($probe) -ne 'workspace-ok') { throw 'workspace read mismatch' }
[IO.File]::Delete($probe)
if ([IO.File]::Exists($probe)) { throw 'workspace delete failed' }
'workspace-ok'`,
		Dir:     workspace,
		Timeout: 20 * time.Second,
		Constraints: sandbox.Constraints{
			Route:      sandbox.RouteSandbox,
			Backend:    sandbox.BackendWindows,
			Permission: sandbox.PermissionWorkspaceWrite,
			Network:    sandbox.NetworkEnabled,
		},
	})
	if err != nil || !strings.Contains(result.Stdout, "git-pointer-write-denied") || !strings.Contains(result.Stdout, "workspace-ok") {
		t.Fatalf("linked worktree probe = %+v, %v", result, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != pointer {
		t.Fatalf("git pointer changed: %q, %v", got, err)
	}
}
