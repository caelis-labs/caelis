//go:build windows

package acl

import (
	"bytes"
	"fmt"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/win32"

	"golang.org/x/sys/windows"
)

// Older hosts prepared file denies with directory inheritance flags. The
// exact baseline and postimage together identify that compatibility case.
func reconcileFileDeny(path string, current daclSnapshot, prior ACEReceipt, parentGrant *ACEReceipt) (ACEReceipt, error) {
	raw := nonInheritingACE(prior.RawACE)
	if countExactACE(current.aces, prior.RawACE) != 0 {
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
	switch countExactACE(current.aces, raw) {
	case 0:
		if !matchesHistoricalFileDeny(current, prior, parentGrant) ||
			prior.AppliedDACLControl != expectedPostWriteDACLControl(current.daclControl) {
			return ACEReceipt{}, fmt.Errorf("acl: historical file deny baseline or postimage changed for %s", path)
		}
		fresh := newACEReceipt(path, current, raw, 0, true, prior.AppliedDACLControl)
		fresh.NonInheritingFile = true
		return fresh, nil
	case 1:
		if current.daclControl != prior.AppliedDACLControl {
			return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
		}
		baseline := current
		baseline.aces, _ = removeOneExactACE(current.aces, raw)
		baseline.daclControl = prior.DACLControl
		if !matchesHistoricalFileDeny(baseline, prior, parentGrant) {
			return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
		}
		// Require the actual deny to occupy the same slot, so a different ACE
		// order cannot be mistaken for Windows clearing the inheritance flags.
		postimage := prior
		postimage.RawACE = raw
		if !equalACESequence(spliceReceiptACE(baseline, postimage).aces, current.aces) {
			return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
		}
		borrowed := newACEReceipt(path, current, raw, 1, false, current.daclControl)
		borrowed.NonInheritingFile = true
		borrowed.PriorOwnedDeny = &prior
		return borrowed, nil
	default:
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
}

// matchesHistoricalFileDeny accepts exactly the historical ordered ACL or
// that ACL with the verified direct parent's newly inherited grant.
func matchesHistoricalFileDeny(baseline daclSnapshot, prior ACEReceipt, parentGrant *ACEReceipt) bool {
	matches := func(candidate daclSnapshot) bool {
		return daclSnapshotSHA256(candidate) == prior.BaselineDACLSHA256 &&
			daclSnapshotSHA256(spliceReceiptACE(candidate, prior)) == prior.AppliedDACLSHA256
	}
	if matches(baseline) {
		return true
	}
	if parentGrant == nil || baseline.daclControl != prior.DACLControl || baseline.daclControl&windows.SE_DACL_PROTECTED != 0 {
		return false
	}
	grant := parentGrantForDeny(prior.RawACE)
	if !bytes.Equal(grant, parentGrant.RawACE) || !win32.SameDOSPath(filepath.Dir(prior.Path), parentGrant.Path) {
		return false
	}
	parent, err := readInheritanceParent(prior.Path)
	if err != nil || verifyReceiptSnapshot(*parentGrant, parent) != nil || countExactACE(parent.aces, grant) != 1 {
		return false
	}
	previous, ok := previousInheritanceSnapshot(baseline, parent, grant)
	return ok && matches(previous)
}

// A legacy file deny with only its flag-free occurrence present was not
// removed. Keep its durable provenance until explicit repair resolves it.
func verifyRemovedFileDeny(receipt ACEReceipt, current daclSnapshot) error {
	if !current.directory && isInheritableWriteDeny(receipt.RawACE) && countExactACE(current.aces, nonInheritingACE(receipt.RawACE)) != 0 {
		return &OwnershipAmbiguousError{Path: receipt.Path}
	}
	return nil
}

func nonInheritingACE(raw []byte) []byte {
	result := bytes.Clone(raw)
	result[1] = 0
	return result
}
