//go:build windows

package windows

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
)

func TestExplicitRepairSandboxProbe(t *testing.T) {
	for _, scope := range []string{"workspace", "scratch"} {
		t.Run(scope, func(t *testing.T) {
			cwd := filepath.Join(t.TempDir(), "work '$() & space")
			if err := os.Mkdir(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			cfg := sandbox.Config{CWD: cwd, StateDir: t.TempDir()}
			if scope == "workspace" {
				cfg.WritableRoots = []string{cwd}
			}
			rt, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			r := rt.(*runtime)
			if err := r.Repair(t.Context()); err != nil {
				t.Fatal(err)
			}
			check := r.Status().Setup.Checks[0]
			if got := check.Details["repair_probe_scope"]; got != scope || check.Required {
				t.Fatalf("workspace check = %+v, want probe scope %s", check, scope)
			}
			entries, err := os.ReadDir(cwd)
			if err != nil || len(entries) != 0 {
				t.Fatalf("after repair entries = %v, err = %v", entries, err)
			}
			if scope == "scratch" {
				p, err := r.inspectPolicyForRequest(sandbox.CommandRequest{Dir: cwd})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := verifyRepairProbe(t.Context(), p, cwd, func() {}); err == nil {
					t.Fatal("restricted token wrote to read-only workspace")
				}
			}
		})
	}
}

func TestExplicitRepairPreservesCanonicalHistoricalDeny(t *testing.T) {
	cwd := t.TempDir()
	protected := filepath.Join(cwd, ".codex")
	nested := filepath.Join(protected, "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	rt, err := New(sandbox.Config{
		CWD:              cwd,
		StateDir:         t.TempDir(),
		HostAuthorityDir: t.TempDir(),
		WritableRoots:    []string{cwd},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r := rt.(*runtime)
	policy, err := r.policyForRequest(sandbox.CommandRequest{Dir: cwd})
	if err != nil {
		t.Fatal(err)
	}
	sid := policy.sidForWriteRoot(cwd)
	deny := acl.Entry{Principal: sid, Mode: acl.Deny, Rights: acl.Write, Inherit: true}
	original, err := acl.PrepareExactFileDACLEntry(protected, deny)
	if err != nil {
		t.Fatal(err)
	}
	grant := acl.Entry{Principal: sid, Mode: acl.Grant, Rights: acl.Modify, Inherit: true}
	parentGrant, err := acl.EnsureExactFileDACLEntry(cwd, grant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acl.EnsureExactFileDACLEntry(protected, deny); err != nil {
		t.Fatal(err)
	}
	// The resulting ACL matches the old deny postimage plus the inherited
	// parent grant, regardless of who actually installed the explicit deny.
	manifest := workspaceManifestForPolicy(policy)
	manifest.Phase = manifestPhasePrepared
	manifest.ManagedReceipts = []manifestReceipt{
		{Path: cwd, Entry: grant, Receipt: parentGrant, Applied: true},
		{Path: protected, Entry: deny, Receipt: original},
	}
	if err := r.persistManifest(manifest); err != nil {
		t.Fatal(err)
	}
	var ambiguous *acl.OwnershipAmbiguousError
	if err := r.Prepare(t.Context()); !errors.As(err, &ambiguous) {
		t.Fatalf("Prepare = %v, want historical ownership conflict", err)
	}
	if err := r.Repair(t.Context()); err != nil {
		t.Fatal(err)
	}
	durable, err := r.readManifest()
	if err != nil {
		t.Fatal(err)
	}
	index := receiptIndex(durable.ManagedReceipts, receiptEffectKey(protected, deny))
	if durable.Phase != manifestPhaseActive || index < 0 {
		t.Fatalf("repaired manifest phase = %s, deny index = %d", durable.Phase, index)
	}
	managed := durable.ManagedReceipts[index]
	if !managed.Applied || managed.Receipt.Owned || managed.Receipt.PriorOwnedDeny == nil || !sameACEReceipt(*managed.Receipt.PriorOwnedDeny, original) {
		t.Fatalf("expected the canonical borrowed deny to retain its prior receipt: %+v", managed)
	}
	ledger, err := r.readHostReceiptLedger()
	if err != nil {
		t.Fatal(err)
	}
	index = hostReceiptIndex(ledger, protected, deny)
	if index < 0 || !ledger.Effects[index].Applied || !sameACEReceipt(ledger.Effects[index].Receipt, managed.Receipt) {
		t.Fatal("the shared Host ledger did not commit the same borrowed receipt")
	}
	decisions, err := filepath.Glob(filepath.Join(r.hostReceiptAuthorityRoot, "external_write_deny_*.json"))
	if err != nil || len(decisions) != 1 {
		t.Fatalf("durable historical deny decision = %v, %v", decisions, err)
	}
	check := r.Status().Setup.Checks[0]
	if check.Required || check.Details["repair_probe_scope"] != "workspace" || check.Details["historical_denies_preserved"] != protected {
		t.Fatalf("unexpected repair diagnostics: %+v", check)
	}
	for _, path := range []string{protected, nested} {
		if _, err := verifyRepairProbe(t.Context(), policy, path, func() {}); err == nil {
			t.Fatalf("restricted token could write to protected directory %s", path)
		}
	}
}

func TestExplicitRepairSandboxProbeFailurePreservesACLSuccess(t *testing.T) {
	cwd := t.TempDir()
	rt, err := New(sandbox.Config{CWD: cwd, StateDir: t.TempDir(), WritableRoots: []string{cwd}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r := rt.(*runtime)
	p, err := r.policyForRequest(sandbox.CommandRequest{Dir: cwd})
	if err != nil {
		t.Fatal(err)
	}
	// A separate deny ACE models a filesystem restriction that survives repair.
	receipt, err := acl.EnsureExactFileDACLEntry(cwd, acl.Entry{Principal: p.sidForWriteRoot(cwd), Rights: acl.Write, Mode: acl.Deny, Inherit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := acl.RemoveFileDACLReceipt(cwd, receipt); err != nil {
			t.Error(err)
		}
	}()
	if err := r.Repair(t.Context()); err == nil || !strings.Contains(err.Error(), "ACL repair succeeded but sandbox workspace create/read/delete verification failed") {
		t.Fatalf("Repair returned %v", err)
	}
	if check := r.Status().Setup.Checks[0]; !check.Current || check.Required {
		t.Fatalf("probe failure invalidated ACL setup: %+v", check)
	}
}

func TestRepairProbeDirectoryHonorsDenyWrite(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, ".git", "refs")
	env := t.TempDir()
	got, scope := repairProbeDirectory(cwd, env, []string{root}, []string{filepath.Join(root, ".git")})
	if got != sandboxTempRoot(env) || scope != "scratch" {
		t.Fatalf("probe directory = %q (%s)", got, scope)
	}
}
