//go:build windows

package windows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/win32"
	"golang.org/x/sys/windows"
)

func TestPreparedGrantRecoveryAfterOwnerChange(t *testing.T) {
	for _, tc := range []struct {
		name            string
		grantPresent    bool
		changedIdentity bool
		ledgerOnly      bool
	}{
		{name: "absent grant"},
		{name: "pending grant from another manifest", ledgerOnly: true},
		{name: "ambiguous grant", grantPresent: true},
		{name: "different file", changedIdentity: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			rt, err := New(sandbox.Config{CWD: workspace, StateDir: t.TempDir(), WritableRoots: []string{workspace}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			r := rt.(*runtime)
			policy, err := r.policyForRequestMode(sandbox.CommandRequest{Dir: workspace}, ensureModeBackgroundRefresh)
			if err != nil {
				t.Fatal(err)
			}
			effect := receiptEffect{Path: workspace, Entry: acl.Entry{Principal: policy.sidForWriteRoot(workspace), Mode: acl.Grant, Rights: acl.Modify, Inherit: true}}
			current, err := acl.PrepareExactFileDACLEntry(effect.Path, effect.Entry)
			if err != nil {
				t.Fatal(err)
			}
			if tc.grantPresent {
				if err := acl.EnsureFileDACLReceipt(workspace, current); err != nil {
					t.Fatal(err)
				}
			}
			// Model the previous owner's durable record without requiring WRITE_OWNER.
			old := current
			old.OwnerSID = "S-1-5-21-9-8-7-6"
			if tc.changedIdentity {
				old.FileIdentity.FileID[0] ^= 1
			}
			manifest := workspaceManifestForPolicy(policy)
			manifest.Phase = manifestPhasePrepared
			manifest.ManagedReceipts = []manifestReceipt{{Path: workspace, Entry: effect.Entry, Receipt: old}}
			if tc.ledgerOnly {
				err = r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
					_, err := r.registerHostReceipt(ledger, &manifest.ManagedReceipts[0], "another-workspace-manifest")
					return err
				})
			} else {
				err = r.persistManifest(manifest)
			}
			if err != nil {
				t.Fatal(err)
			}
			r.stateCoordinator.aclMu.Lock()
			err = r.activateReceiptPolicyLocked(context.Background(), policy, true)
			r.stateCoordinator.aclMu.Unlock()
			rejected := tc.grantPresent || tc.changedIdentity
			if (err != nil) != rejected {
				t.Fatalf("recovery error = %v, want rejection %t", err, rejected)
			}
			var ambiguous *acl.OwnershipAmbiguousError
			if tc.grantPresent && !errors.As(err, &ambiguous) {
				t.Fatalf("recovery error = %v, want ambiguous ownership", err)
			}
			durable, err := r.readManifest()
			if err != nil {
				t.Fatal(err)
			}
			ledger, err := r.readHostReceiptLedger()
			if err != nil {
				t.Fatal(err)
			}
			mi := receiptIndex(durable.ManagedReceipts, receiptEffectKey(workspace, effect.Entry))
			li := hostReceiptIndex(ledger, workspace, effect.Entry)
			if mi < 0 || li < 0 {
				t.Fatal("workspace grant missing from manifest or Host ledger")
			}
			wantReceipt, wantPhase := current, manifestPhaseActive
			if rejected {
				wantReceipt, wantPhase = old, manifestPhasePrepared
			}
			managed, host := durable.ManagedReceipts[mi], ledger.Effects[li]
			if durable.Phase != wantPhase || managed.Applied == rejected || host.Applied == rejected || !sameACEReceipt(managed.Receipt, wantReceipt) || !sameACEReceipt(host.Receipt, wantReceipt) {
				t.Fatalf("unexpected durable state: phase %s, manifest %+v, Host %+v", durable.Phase, managed, host)
			}
			wantCount := uint32(1)
			if tc.changedIdentity {
				wantCount = 0
			}
			if n, err := acl.ExactFileDACLEntryCount(workspace, effect.Entry); err != nil || n != wantCount {
				t.Fatalf("exact grant count = %d, %v; want %d", n, err, wantCount)
			}
		})
	}
}

func TestPreparedDenyRecoveryKeepsCanonicalReceiptPending(t *testing.T) {
	workspace := t.TempDir()
	protected := filepath.Join(workspace, ".codex")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	rt, err := New(sandbox.Config{
		CWD:              workspace,
		StateDir:         t.TempDir(),
		HostAuthorityDir: t.TempDir(),
		WritableRoots:    []string{workspace},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r := rt.(*runtime)
	policy, err := r.policyForRequestMode(sandbox.CommandRequest{Dir: workspace}, ensureModeBackgroundRefresh)
	if err != nil {
		t.Fatal(err)
	}
	entry := acl.Entry{Principal: policy.sidForWriteRoot(workspace), Mode: acl.Deny, Rights: acl.Write, Inherit: true}
	pending, err := acl.PrepareExactFileDACLEntry(protected, entry)
	if err != nil {
		t.Fatal(err)
	}
	canonical := manifestReceipt{Path: protected, Entry: entry, Receipt: pending}
	if err := r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		_, err := r.registerHostReceipt(ledger, &canonical, "other-store")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := acl.EnsureFileDACLReceipt(protected, pending); err != nil {
		t.Fatal(err)
	}
	unrelated := acl.Entry{Principal: "S-1-5-21-9-8-7-6", Mode: acl.Grant, Rights: acl.ReadExecute}
	unrelatedReceipt, err := acl.EnsureExactFileDACLEntry(protected, unrelated)
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := acl.PrepareExactFileDACLEntry(protected, entry)
	if err != nil {
		t.Fatal(err)
	}
	if borrowed.Owned {
		t.Fatal("matching deny should be borrowed when preparing against the changed DACL")
	}
	manifest := workspaceManifestForPolicy(policy)
	manifest.Phase = manifestPhasePrepared
	manifest.ManagedReceipts = []manifestReceipt{{Path: protected, Entry: entry, Receipt: borrowed, Applied: true}}
	if err := r.persistManifest(manifest); err != nil {
		t.Fatal(err)
	}
	err = r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		return r.finishPreparedReceiptManifest(context.Background(), &manifest, ledger)
	})
	var ambiguous *acl.OwnershipAmbiguousError
	if !errors.As(err, &ambiguous) {
		t.Fatalf("finish prepared manifest error = %v, want ambiguous ownership", err)
	}
	durable, err := r.readManifest()
	if err != nil {
		t.Fatal(err)
	}
	if durable.Phase != manifestPhasePrepared || len(durable.ManagedReceipts) != 1 || durable.ManagedReceipts[0].Applied || !sameACEReceipt(durable.ManagedReceipts[0].Receipt, pending) {
		t.Fatalf("unexpected durable manifest state: %s, %+v", durable.Phase, durable.ManagedReceipts)
	}
	ledger, err := r.readHostReceiptLedger()
	if err != nil {
		t.Fatal(err)
	}
	index := hostReceiptIndex(ledger, protected, entry)
	if index < 0 || ledger.Effects[index].Applied || !sameACEReceipt(ledger.Effects[index].Receipt, pending) {
		t.Fatal("canonical receipt must remain pending in the Host ledger")
	}
	for _, receipt := range []acl.ACEReceipt{pending, unrelatedReceipt} {
		if err := acl.VerifyFileDACLReceipt(protected, receipt); err != nil {
			t.Fatalf("ACE after refused recovery: %v", err)
		}
	}
}

func TestProtectHostAuthorityAlreadyOwnedWithModifyAccess(t *testing.T) {
	root := t.TempDir()
	sid, err := win32.CurrentProcessUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := acl.ReplaceFileOwnerAndDACL(root, sid, true, acl.Entry{Principal: sid, Rights: acl.FullControl, Mode: acl.Set}); err != nil {
		// A newly created directory already has the non-elevated user's owner.
		info, inspectErr := acl.InspectFileDACL(root)
		if inspectErr != nil || info.OwnerSID != sid {
			t.Fatalf("prepare Host-owned directory: %v (%v)", err, inspectErr)
		}
	}
	if err := acl.ReplaceFileDACL(root, true, acl.Entry{Principal: sid, Rights: acl.Modify, Mode: acl.Set}); err != nil {
		t.Fatal(err)
	}
	if err := protectHostAuthorityObject(root, sid, true); err != nil {
		t.Fatalf("protect already-owned authority without WRITE_OWNER: %v", err)
	}
}

func TestReplaceHostReceiptFileRetriesTransientErrorsWithSourceIntact(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "ledger.tmp")
	destination := filepath.Join(dir, "ledger.json")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	transientErrors := []error{
		windows.ERROR_ACCESS_DENIED,
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
	}
	attempts, sleeps := 0, 0
	err := replaceHostReceiptFileWith(source, destination, func(from, to string) error {
		attempts++
		if data, err := os.ReadFile(from); err != nil || string(data) != "new" {
			t.Fatalf("source on attempt %d = %q, %v; want intact contents", attempts, data, err)
		}
		if attempts <= len(transientErrors) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: transientErrors[attempts-1]}
		}
		return os.Rename(from, to)
	}, func(delay time.Duration) {
		if delay != 10*time.Millisecond {
			t.Fatalf("retry delay = %v, want 10ms", delay)
		}
		sleeps++
	})
	if err != nil {
		t.Fatalf("replaceHostReceiptFileWith() error = %v", err)
	}
	if attempts != 4 || sleeps != 3 {
		t.Fatalf("replacement took %d attempts and %d sleeps, want 4 attempts and 3 sleeps", attempts, sleeps)
	}
	if data, err := os.ReadFile(destination); err != nil || string(data) != "new" {
		t.Fatalf("destination after replacement = %q, %v; want new contents", data, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source after replacement error = %v, want removed by rename", err)
	}
}

func TestReplaceHostReceiptFileRetryExhaustionLeavesSourceForCaller(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "ledger.tmp")
	destination := filepath.Join(dir, "ledger.json")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}

	attempts, sleeps := 0, 0
	err := replaceHostReceiptFileWith(source, destination, func(from, to string) error {
		attempts++
		if data, err := os.ReadFile(from); err != nil || string(data) != "new" {
			t.Fatalf("source on attempt %d = %q, %v; want intact contents", attempts, data, err)
		}
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: windows.ERROR_SHARING_VIOLATION}
	}, func(time.Duration) {
		sleeps++
	})
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("replaceHostReceiptFileWith() error = %v, want sharing violation", err)
	}
	if attempts != 20 || sleeps != 19 {
		t.Fatalf("replacement took %d attempts and %d sleeps, want 20 attempts and 19 sleeps", attempts, sleeps)
	}
	if data, err := os.ReadFile(source); err != nil || string(data) != "new" {
		t.Fatalf("source after retry exhaustion = %q, %v; want intact contents for caller cleanup", data, err)
	}
}

func TestPersistHostReceiptLedgerCleansTemporaryFileAfterReplaceFailure(t *testing.T) {
	root := t.TempDir()
	rt := &runtime{hostReceiptAuthorityRoot: root}
	path := rt.hostReceiptLedgerPath()
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatalf("WriteFile(existing ledger) error = %v", err)
	}
	replaceErr := errors.New("replace failed")
	var temporary string
	err := rt.persistHostReceiptLedgerWithReplace(hostReceiptLedger{}, func(source, destination string) error {
		temporary = source
		if destination != path {
			t.Fatalf("replace destination = %q, want %q", destination, path)
		}
		if _, statErr := os.Stat(source); statErr != nil {
			t.Fatalf("temporary source before replace error = %v", statErr)
		}
		return replaceErr
	})
	if !errors.Is(err, replaceErr) {
		t.Fatalf("persistHostReceiptLedgerWithReplace() error = %v, want replace failure", err)
	}
	if temporary == "" {
		t.Fatal("replace seam did not observe temporary source")
	}
	if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary source after terminal failure error = %v, want removed", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "old" {
		t.Fatalf("ledger after failed commit = %q/%v, want old contents", data, err)
	}
}
