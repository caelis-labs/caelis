//go:build windows

package windows

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
)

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
