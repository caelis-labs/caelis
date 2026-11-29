//go:build windows

package acl

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLinkedWorktreeFileDenyReceiptRoundTrip(t *testing.T) {
	path, entry, baseline := linkedWorktreeDACLFixture(t)
	receipt, err := PrepareExactFileDACLEntry(path, entry)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.NonInheritingFile || !receipt.Owned || receipt.RawACE[1] != 0 {
		t.Fatalf("expected a flag-free owned file deny, got %+v", receipt)
	}
	if err := ValidateACEReceiptEntry(receipt, entry); err != nil {
		t.Fatal(err)
	}
	withoutFileKind := receipt
	withoutFileKind.NonInheritingFile = false
	if err := ValidateACEReceiptEntry(withoutFileKind, entry); err == nil {
		t.Fatal("flag-free receipt matched an inheritable entry without file provenance")
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	checkLinkedWorktreeOwnedDeny(t, path, entry, baseline, receipt)
}

func TestLinkedWorktreeFileDenyRecoversUnwrittenLegacyReceipt(t *testing.T) {
	path, entry, baseline := linkedWorktreeDACLFixture(t)
	prior := legacyLinkedWorktreeDeny(t, path, entry, baseline)
	if err := EnsureFileDACLReceipt(path, prior); err == nil || !strings.Contains(err.Error(), "requires journal recovery") {
		t.Fatalf("applied inheritable legacy receipt directly: %v", err)
	}
	normalized, err := ReconcilePreparedDeny(path, prior, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !normalized.NonInheritingFile || !normalized.Owned || normalized.RawACE[1] != 0 || normalized.BaselineDACLSHA256 != prior.BaselineDACLSHA256 || normalized.AppliedDACLSHA256 == prior.AppliedDACLSHA256 {
		t.Fatalf("wrong normalized legacy file receipt: %+v", normalized)
	}
	checkLinkedWorktreeOwnedDeny(t, path, entry, baseline, normalized)
}

func TestLinkedWorktreeFileDenyPreservesAmbiguousLegacyReceipt(t *testing.T) {
	path, entry, baseline := linkedWorktreeDACLFixture(t)
	prior := legacyLinkedWorktreeDeny(t, path, entry, baseline)
	if _, err := EnsureExactFileDACLEntry(path, entry); err != nil {
		t.Fatal(err)
	}
	live := readTestSnapshot(t, path)
	var ambiguous *OwnershipAmbiguousError
	borrowed, err := ReconcilePreparedDeny(path, prior, nil)
	if err != nil {
		t.Fatal(err)
	}
	if borrowed.Owned || borrowed.PriorOwnedDeny == nil || borrowed.PriorOwnedDeny.AppliedDACLSHA256 != prior.AppliedDACLSHA256 {
		t.Fatalf("historical receipt must preserve the original as evidence: %+v", borrowed)
	}
	if err := ValidateACEReceiptEntry(borrowed, entry); err != nil {
		t.Fatal(err)
	}
	if err := EnsureFileDACLReceipt(path, borrowed); err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveFileDACLReceipt(path, borrowed); removed || err != nil {
		t.Fatalf("remove borrowed file deny = %t, %v", removed, err)
	}
	if got := daclSnapshotSHA256(readTestSnapshot(t, path)); got != daclSnapshotSHA256(live) {
		t.Fatal("borrowing or retiring the historical restriction changed the file ACL")
	}

	changed := prior
	changed.AppliedDACLSHA256 = strings.Repeat("0", 64)
	if _, err := ReconcilePreparedDeny(path, changed, nil); !errors.As(err, &ambiguous) {
		t.Fatalf("recovery of a different historical postimage = %v, want refusal", err)
	}
	unrelated := Entry{Principal: "S-1-5-21-9-8-7-6", Mode: Grant, Rights: ReadExecute}
	if _, err := EnsureExactFileDACLEntry(path, unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcilePreparedDeny(path, prior, nil); !errors.As(err, &ambiguous) {
		t.Fatalf("recovery with unrelated DACL change = %v, want refusal", err)
	}
	if err := VerifyFileDACLReceipt(path, borrowed); err != nil {
		t.Fatalf("unrelated edit broke verification of an already adopted deny: %v", err)
	}
}

func TestLinkedWorktreeFileDenyRecoversWithNewlyInheritedParentGrant(t *testing.T) {
	path, entry, baseline := linkedWorktreeDACLFixture(t)
	grant, err := PrepareExactFileDACLEntry(filepath.Dir(path), Entry{
		Principal: entry.Principal, Mode: Grant, Rights: Modify, Inherit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	historical := baseline
	historical.aces, _ = removeOneExactACE(baseline.aces, inheritedGrantForChild(grant.RawACE, false))
	prior := legacyLinkedWorktreeDeny(t, path, entry, historical)
	if _, err := EnsureExactFileDACLEntry(path, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcilePreparedDeny(path, prior, nil); err == nil {
		t.Fatal("newly inherited grant accepted without a parent receipt")
	}
	borrowed, err := ReconcilePreparedDeny(path, prior, &grant)
	if err != nil || borrowed.Owned || borrowed.PriorOwnedDeny == nil {
		t.Fatalf("recovered receipt: %+v, %v", borrowed, err)
	}
	if err := VerifyFileDACLReceipt(path, borrowed); err != nil {
		t.Fatal(err)
	}
}

func linkedWorktreeDACLFixture(t *testing.T) (string, Entry, daclSnapshot) {
	t.Helper()
	root := t.TempDir()
	grant, err := EnsureExactFileDACLEntry(root, Entry{Principal: testCapabilitySID, Mode: Grant, Rights: Modify, Inherit: true})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".git")
	if err := os.WriteFile(path, []byte("gitdir: ../repo/.git/worktrees/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline := readTestSnapshot(t, path)
	inherited := nonInheritingACE(grant.RawACE)
	inherited[1] = windows.INHERITED_ACE
	if baseline.directory || countExactACE(baseline.aces, inherited) != 1 {
		t.Fatal("fixture requires a regular file already inheriting the workspace grant")
	}
	return path, Entry{Principal: testCapabilitySID, Mode: Deny, Rights: Write, Inherit: true}, baseline
}

func legacyLinkedWorktreeDeny(t *testing.T, path string, entry Entry, baseline daclSnapshot) ACEReceipt {
	t.Helper()
	raw, err := exactACE(entry)
	if err != nil {
		t.Fatal(err)
	}
	return newACEReceipt(path, baseline, raw, 0, true, expectedPostWriteDACLControl(baseline.daclControl))
}

func checkLinkedWorktreeOwnedDeny(t *testing.T, path string, entry Entry, baseline daclSnapshot, receipt ACEReceipt) {
	t.Helper()
	if err := EnsureFileDACLReceipt(path, receipt); err != nil {
		t.Fatal(err)
	}
	if err := EnsureFileDACLReceipt(path, receipt); err != nil {
		t.Fatalf("retry before the applied commit: %v", err)
	}
	if count, err := ExactFileDACLEntryCount(path, entry); count != 1 || err != nil {
		t.Fatalf("exact file deny count = %d, %v", count, err)
	}
	if removed, err := RemoveFileDACLReceipt(path, receipt); !removed || err != nil {
		t.Fatalf("remove owned file deny = %t, %v", removed, err)
	}
	after := readTestSnapshot(t, path)
	if err := verifyPostWriteObject(baseline, after, receipt.AppliedDACLControl); err != nil || !equalACESequence(baseline.aces, after.aces) {
		t.Fatalf("file metadata or original ACEs changed after round trip: %v", err)
	}
}
