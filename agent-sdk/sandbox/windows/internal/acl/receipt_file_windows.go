//go:build windows

package acl

import (
	"bytes"
	"fmt"
)

// Older hosts prepared file denies with directory inheritance flags. The
// exact baseline and postimage together identify that compatibility case.
func reconcileFileDeny(path string, current daclSnapshot, prior ACEReceipt, preserve bool) (ACEReceipt, error) {
	raw := nonInheritingACE(prior.RawACE)
	if countExactACE(current.aces, prior.RawACE) != 0 {
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
	switch countExactACE(current.aces, raw) {
	case 0:
		if daclSnapshotSHA256(current) != prior.BaselineDACLSHA256 || current.daclControl != prior.DACLControl ||
			daclSnapshotSHA256(spliceReceiptACE(current, prior)) != prior.AppliedDACLSHA256 ||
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
		if daclSnapshotSHA256(baseline) != prior.BaselineDACLSHA256 ||
			daclSnapshotSHA256(spliceReceiptACE(baseline, prior)) != prior.AppliedDACLSHA256 {
			return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
		}
		// Require the actual deny to occupy the same slot, so a different ACE
		// order cannot be mistaken for Windows clearing the inheritance flags.
		postimage := prior
		postimage.RawACE = raw
		if !equalACESequence(spliceReceiptACE(baseline, postimage).aces, current.aces) {
			return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
		}
		if !preserve {
			return ACEReceipt{}, fmt.Errorf("acl: %w; historical file deny differs only in inheritance flags; explicit repair can retain the deny under external ownership", &OwnershipAmbiguousError{Path: path})
		}
		borrowed := newACEReceipt(path, current, raw, 1, false, current.daclControl)
		borrowed.NonInheritingFile = true
		borrowed.PriorOwnedDeny = &prior
		return borrowed, nil
	default:
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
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
