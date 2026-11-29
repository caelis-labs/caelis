//go:build windows

package windows

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
	"golang.org/x/sys/windows"
)

func TestHostLedgerScopesRecoveryEvidenceToTheSelectedEffect(t *testing.T) {
	authority := t.TempDir()
	first, err := New(sandbox.Config{CWD: t.TempDir(), StateDir: t.TempDir(), HostAuthorityDir: authority})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := New(sandbox.Config{CWD: t.TempDir(), StateDir: t.TempDir(), HostAuthorityDir: authority})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	r := first.(*runtime)
	path := filepath.Join(r.cfg.CWD, ".git")
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := acl.Entry{Principal: "S-1-5-21-9-8-7-6", Mode: acl.Deny, Rights: acl.Write, Inherit: true}
	receipt, err := acl.PrepareExactFileDACLEntry(path, entry)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.NonInheritingFile {
		t.Fatal("fixture requires a receipt with recovery fields")
	}
	managed := manifestReceipt{Path: path, Entry: entry, Receipt: receipt}
	if err := r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		_, err := r.registerHostReceipt(ledger, &managed, "first-workspace")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sidecar, err := r.receiptRecoveryEvidencePath(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(ledger *hostReceiptLedger) error {
		_, err := r.hostReceiptForEffect(ledger, receiptEffect{Path: path, Entry: entry})
		return err
	}
	if err := r.withHostReceiptLedger(lookup); err != nil {
		t.Fatalf("the complete receipt should be usable: %v", err)
	}
	// Model the other Host persisting the ledger without the recovery fields.
	if err := r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		ledger.Effects[0].Receipt = v2Receipt(receipt)
		return r.persistHostReceiptLedger(*ledger)
	}); err != nil {
		t.Fatal(err)
	}
	release, err := second.(*runtime).beginRuntimeUse()
	if err != nil {
		t.Fatalf("unrelated Workspace admission failed: %v", err)
	}
	release()
	if err := r.withHostReceiptLedger(lookup); err == nil || !strings.Contains(err.Error(), "decode receipt evidence") {
		t.Fatalf("the effect that needs its recovery evidence returned %v", err)
	}
}

func TestHostLedgerMigratesLinkedWorktreeFileEntryForV2Reader(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".git")
	if err := os.WriteFile(path, []byte("gitdir: ../repo/.git/worktrees/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(sandbox.Config{CWD: root, StateDir: t.TempDir(), HostAuthorityDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r := rt.(*runtime)
	entry := acl.Entry{Principal: "S-1-5-21-9-8-7-6", Mode: acl.Deny, Rights: acl.Write, Inherit: true}
	receipt, err := acl.PrepareExactFileDACLEntry(path, entry)
	if err != nil {
		t.Fatal(err)
	}
	canonicalEntry := entry
	canonicalEntry.Inherit = false
	canonicalReceipt := receipt
	canonicalReceipt.NonInheritingFile = false
	if err := r.persistHostReceiptLedger(hostReceiptLedger{Effects: []hostReceiptEffect{
		{Path: path, Entry: entry, Receipt: receipt, References: []string{"first-store", "second-store"}},
		{Path: path, Entry: canonicalEntry, Receipt: canonicalReceipt, References: []string{"second-store", "third-store"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := r.withHostReceiptLedger(func(ledger *hostReceiptLedger) error {
		if len(ledger.Effects) != 1 || ledger.Effects[0].Entry.Inherit {
			t.Fatalf("expected one canonical file entry, got %+v", ledger.Effects)
		}
		if i := hostReceiptIndex(*ledger, path, entry); i != 0 {
			t.Fatalf("legacy policy key found ledger index %d, want 0", i)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(r.hostReceiptLedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	var disk hostReceiptLedger
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatal(err)
	}
	record := disk.Effects[0]
	if record.Entry.Inherit || record.Applied || len(record.References) != 3 || !sameACEReceipt(record.Receipt, receipt) {
		t.Fatalf("migration changed receipt provenance or reference state: %+v", record)
	}
	// The original v2 reader ignores the marker and compares the raw ACE to
	// the persisted entry. Exercise that strict match on the migrated bytes.
	record.Receipt.NonInheritingFile = false
	if err := acl.ValidateACEReceiptEntry(record.Receipt, record.Entry); err != nil {
		t.Fatalf("original v2 validator rejected the storage form: %v", err)
	}
	if count, err := acl.ExactFileDACLEntryCount(path, entry); count != 0 || err != nil {
		t.Fatalf("ledger-only migration changed the DACL: count = %d, %v", count, err)
	}
}

func TestHostLedgerReadsLegacyShortPathWithoutChangingReceipt(t *testing.T) {
	workspace := t.TempDir()
	input, err := windows.UTF16PtrFromString(workspace)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, 32768)
	length, err := windows.GetShortPathName(input, &buffer[0], uint32(len(buffer)))
	if err != nil || length == 0 || length >= uint32(len(buffer)) {
		t.Skipf("8.3 path unavailable: %v", err)
	}
	short := windows.UTF16ToString(buffer[:length])
	entry := acl.Entry{Principal: "S-1-5-21-9-8-7-6", Mode: acl.Grant, Rights: acl.Modify, Inherit: true}
	receipt, err := acl.PrepareExactFileDACLEntry(short, entry)
	if err != nil {
		t.Fatal(err)
	}
	long := canonicalReceiptPath(workspace)
	if durablePathKey(short) == durablePathKey(long) {
		t.Skip("workspace has no distinct 8.3 path")
	}
	if durablePathKey(receipt.Path) != durablePathKey(long) {
		t.Fatalf("new receipt path = %q, want %q", receipt.Path, long)
	}
	legacy := receipt
	legacy.Path = short
	rt, err := New(sandbox.Config{CWD: workspace, StateDir: t.TempDir(), HostAuthorityDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r := rt.(*runtime)
	for _, path := range []string{long, short} {
		if err := r.persistHostReceiptLedger(hostReceiptLedger{Effects: []hostReceiptEffect{
			{Path: path, Entry: entry, Receipt: legacy},
		}}); err != nil {
			t.Fatal(err)
		}
		ledger, err := r.readHostReceiptLedger()
		if err != nil {
			t.Fatal(err)
		}
		if hostReceiptIndex(ledger, short, entry) != 0 || !sameACEReceipt(ledger.Effects[0].Receipt, legacy) {
			t.Fatal("ledger changed the legacy evidence or lost its path key")
		}
	}
	if err := r.persistHostReceiptLedger(hostReceiptLedger{Effects: []hostReceiptEffect{
		{Path: t.TempDir(), Entry: entry, Receipt: legacy},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.readHostReceiptLedger(); err == nil || !strings.Contains(err.Error(), "mismatched path") {
		t.Fatalf("different path was accepted: %v", err)
	}
}
