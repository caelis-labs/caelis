//go:build windows

package acl

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/win32"

	"golang.org/x/sys/windows"
)

const inheritDirectory = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE

// ReconcilePreparedDeny checks whether the historical deny needs flag
// normalization on a file or a verified inherited grant on a directory.
// For directories, parentGrant is the applied parent grant from the Host
// ledger, if available. The caller must persist any replacement before use.
// Recovery retains a fingerprint-verified existing deny as borrowed when its owner is unproven.
func ReconcilePreparedDeny(path string, receipt ACEReceipt, parentGrant *ACEReceipt) (ACEReceipt, error) {
	if err := validateACEReceipt(receipt); err != nil {
		return ACEReceipt{}, err
	}
	if !receipt.Owned || receipt.InheritedParent != nil || !isInheritableWriteDeny(receipt.RawACE) {
		return receipt, nil
	}
	object, err := openManagedObject(path, false)
	if err != nil {
		return ACEReceipt{}, err
	}
	defer object.close()
	if object.directory && (parentGrant == nil || receipt.DACLControl&windows.SE_DACL_PROTECTED != 0) {
		return receipt, nil
	}
	current, err := readDACL(object)
	if err != nil {
		return ACEReceipt{}, err
	}
	if err := verifyReceiptIdentity(receipt, current); err != nil {
		return ACEReceipt{}, err
	}
	if !object.directory {
		return reconcileFileDeny(object.path, current, receipt, parentGrant)
	}
	count := countExactACE(current.aces, receipt.RawACE)
	if count == 1 && daclSnapshotSHA256(current) == receipt.AppliedDACLSHA256 {
		return receipt, nil
	}
	grant := parentGrantForDeny(receipt.RawACE)
	if !bytes.Equal(grant, parentGrant.RawACE) || !win32.SameDOSPath(filepath.Dir(object.path), parentGrant.Path) {
		return ACEReceipt{}, fmt.Errorf("acl: parent grant does not match prepared deny on %s", path)
	}
	parent, err := readInheritanceParent(object.path)
	if err != nil {
		return ACEReceipt{}, err
	}
	if err := verifyReceiptSnapshot(*parentGrant, parent); err != nil {
		return ACEReceipt{}, fmt.Errorf("acl: verify parent grant for %s: %w", path, err)
	}
	if countExactACE(parent.aces, grant) != 1 {
		return ACEReceipt{}, fmt.Errorf("acl: parent grant for %s is not unique", path)
	}
	if count == 0 {
		if err := verifyReceiptControl(receipt.Path, receipt.DACLControl, current); err != nil {
			return ACEReceipt{}, err
		}
		projected, err := projectParentGrant(current, parent, grant)
		if err != nil {
			return ACEReceipt{}, fmt.Errorf("acl: predict inherited parent grant on %s: %w", path, err)
		}
		observedHash := daclSnapshotSHA256(current)
		projectedHash := daclSnapshotSHA256(projected)
		if observedHash == receipt.BaselineDACLSHA256 || projectedHash == receipt.BaselineDACLSHA256 {
			originalBaseline := current
			if projectedHash == receipt.BaselineDACLSHA256 {
				originalBaseline = projected
			}
			if daclSnapshotSHA256(spliceReceiptACE(originalBaseline, receipt)) != receipt.AppliedDACLSHA256 {
				return ACEReceipt{}, fmt.Errorf("acl: original deny postimage changed for %s", path)
			}
			if observedHash == projectedHash {
				return receipt, nil
			}
			postimageHash := daclSnapshotSHA256(spliceReceiptACE(projected, receipt))
			// Readers that only understand the original fields require the
			// inherited grant to materialize before they can attempt a write.
			receipt.BaselineDACLSHA256 = projectedHash
			receipt.AppliedDACLSHA256 = postimageHash
			receipt.InheritedParent = &inheritanceSource{
				FileIdentity:        parent.identity,
				OwnerSID:            parent.ownerSID,
				DACLSHA256:          daclSnapshotSHA256(parent),
				ObservedChildSHA256: observedHash,
			}
			return receipt, nil
		}
		old, ok := previousInheritanceSnapshot(current, parent, grant)
		if ok && daclSnapshotSHA256(old) == receipt.BaselineDACLSHA256 && daclSnapshotSHA256(spliceReceiptACE(old, receipt)) == receipt.AppliedDACLSHA256 {
			return newACEReceipt(object.path, current, receipt.RawACE, 0, true, expectedPostWriteDACLControl(current.daclControl)), nil
		}
		return ACEReceipt{}, fmt.Errorf("acl: DACL baseline changed for receipt path %s", path)
	}
	if count != 1 || current.daclControl != receipt.AppliedDACLControl {
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
	oldApplied, ok := previousInheritanceSnapshot(current, parent, grant)
	if !ok || daclSnapshotSHA256(oldApplied) != receipt.AppliedDACLSHA256 {
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
	oldBaseline := oldApplied
	oldBaseline.aces, _ = removeOneExactACE(oldApplied.aces, receipt.RawACE)
	oldBaseline.daclControl = receipt.DACLControl
	if daclSnapshotSHA256(oldBaseline) != receipt.BaselineDACLSHA256 || !equalACESequence(spliceReceiptACE(oldBaseline, receipt).aces, oldApplied.aces) {
		return ACEReceipt{}, &OwnershipAmbiguousError{Path: path}
	}
	borrowed := newACEReceipt(object.path, current, receipt.RawACE, 1, false, current.daclControl)
	borrowed.PriorOwnedDeny = &receipt
	return borrowed, nil
}

func readInheritanceParent(path string) (daclSnapshot, error) {
	parent, err := openManagedObject(filepath.Dir(path), false)
	if err != nil {
		return daclSnapshot{}, err
	}
	defer parent.close()
	return readDACL(parent)
}

func isInheritableWriteDeny(raw []byte) bool {
	return isWriteDeny(raw) && raw[1] == inheritDirectory
}

func isWriteDeny(raw []byte) bool {
	return raw[0] == windows.ACCESS_DENIED_ACE_TYPE && binary.LittleEndian.Uint32(raw[4:8]) == uint32(rightsMask(Write))
}

func parentGrantForDeny(deny []byte) []byte {
	grant := bytes.Clone(deny)
	grant[0] = windows.ACCESS_ALLOWED_ACE_TYPE
	binary.LittleEndian.PutUint32(grant[4:8], uint32(rightsMask(Modify)))
	return grant
}

func inheritedGrantForChild(grant []byte, directory bool) []byte {
	inherited := bytes.Clone(grant)
	if !directory {
		inherited[1] = 0
	}
	inherited[1] |= windows.INHERITED_ACE
	return inherited
}

// projectParentGrant accepts the simple NTFS inheritance form where raw
// basic ACEs on the parent project one-to-one. Every existing child ACE must
// survive in order. A single new inherited occurrence may come from grant.
func projectParentGrant(child, parent daclSnapshot, grant []byte) (daclSnapshot, error) {
	if child.daclControl&windows.SE_DACL_PROTECTED != 0 || countExactACE(parent.aces, grant) != 1 {
		return daclSnapshot{}, fmt.Errorf("unprotected child and unique parent grant required")
	}
	inheritedGrant := inheritedGrantForChild(grant, child.directory)
	grantCount := countExactACE(child.aces, inheritedGrant)
	if grantCount == 1 {
		return child, nil
	}
	if grantCount != 0 {
		return daclSnapshot{}, fmt.Errorf("inherited parent grant is not unique")
	}
	firstInherited := len(child.aces)
	for i, ace := range child.aces {
		if ace[1]&windows.INHERITED_ACE != 0 {
			firstInherited = i
			break
		}
	}
	projected := append(make([][]byte, 0, len(child.aces)+1), child.aces[:firstInherited]...)
	// The direct parent and child can already share the complete inherited
	// suffix, including Windows' mappable or inherit-only ACEs. If grant is
	// the parent's only explicit propagating ACE, it goes before that suffix.
	if child.directory {
		if parentInherited, ok := soleExplicitInheritedGrant(parent.aces, grant); ok && equalACESequence(child.aces[firstInherited:], parentInherited) {
			child.aces = append(append(projected, inheritedGrant), parentInherited...)
			return child, nil
		}
	} else if parentInherited, ok := soleExplicitInheritedGrant(parent.aces, grant); ok {
		var simpleFileSuffix [][]byte
		for _, ace := range parentInherited {
			if ace[1]&windows.OBJECT_INHERIT_ACE != 0 {
				simpleFileSuffix = append(simpleFileSuffix, inheritedGrantForChild(ace, false))
			}
		}
		if equalACESequence(child.aces[firstInherited:], simpleFileSuffix) {
			child.aces = append(append(projected, inheritedGrant), simpleFileSuffix...)
			return child, nil
		}
	}
	inheritFlags := byte(inheritDirectory)
	if !child.directory {
		inheritFlags = windows.OBJECT_INHERIT_ACE
	}
	for _, ace := range parent.aces {
		if ace[1]&inheritFlags == 0 {
			continue
		}
		if !simpleDirectoryInheritance(ace) {
			return daclSnapshot{}, fmt.Errorf("parent contains an ACE with unsupported inheritance")
		}
		projected = append(projected, inheritedGrantForChild(ace, child.directory))
	}
	if countExactACE(projected, inheritedGrant) != 1 {
		return daclSnapshot{}, fmt.Errorf("projected parent grant is not unique")
	}
	withoutGrant, _ := removeOneExactACE(projected, inheritedGrant)
	if !equalACESequence(withoutGrant, child.aces) {
		return daclSnapshot{}, fmt.Errorf("inheritance would change other ordered ACEs")
	}
	child.aces = projected
	return child, nil
}

func soleExplicitInheritedGrant(aces [][]byte, grant []byte) ([][]byte, bool) {
	firstInherited := len(aces)
	for i, ace := range aces {
		if ace[1]&windows.INHERITED_ACE != 0 {
			firstInherited = min(firstInherited, i)
			continue
		}
		if firstInherited != len(aces) || (ace[1]&inheritDirectory != 0 && !bytes.Equal(ace, grant)) {
			return nil, false
		}
	}
	return aces[firstInherited:], true
}

func simpleDirectoryInheritance(ace []byte) bool {
	if len(ace) < 16 || (ace[0] != windows.ACCESS_ALLOWED_ACE_TYPE && ace[0] != windows.ACCESS_DENIED_ACE_TYPE) ||
		ace[1]&^byte(windows.INHERITED_ACE) != inheritDirectory || binary.LittleEndian.Uint32(ace[4:8])&0xf0000000 != 0 {
		return false
	}
	// Creator Authority SIDs are substituted by Windows during inheritance.
	return !bytes.Equal(ace[10:16], []byte{0, 0, 0, 0, 0, 3})
}

func previousInheritanceSnapshot(current, parent daclSnapshot, grant []byte) (daclSnapshot, bool) {
	inherited := inheritedGrantForChild(grant, current.directory)
	if countExactACE(current.aces, inherited) != 1 {
		return daclSnapshot{}, false
	}
	previous := current
	previous.aces, _ = removeOneExactACE(current.aces, inherited)
	projected, err := projectParentGrant(previous, parent, grant)
	return previous, err == nil && equalACESequence(projected.aces, current.aces)
}

func validateInheritanceReceipt(receipt ACEReceipt) error {
	if receipt.Owned {
		if !isInheritableWriteDeny(receipt.RawACE) || receipt.DACLControl&windows.SE_DACL_PROTECTED != 0 {
			return fmt.Errorf("acl: inheritance receipt requires an unprotected inheritable write deny")
		}
		source := receipt.InheritedParent
		if source == nil || source.FileIdentity.FileID == ([16]byte{}) || strings.TrimSpace(source.OwnerSID) == "" || len(source.DACLSHA256) != 64 ||
			len(source.ObservedChildSHA256) != 64 || source.ObservedChildSHA256 == receipt.BaselineDACLSHA256 || receipt.PriorOwnedDeny != nil {
			return fmt.Errorf("acl: projected inheritance receipt has invalid parent evidence")
		}
		return nil
	}
	prior := receipt.PriorOwnedDeny
	if receipt.InheritedParent != nil || prior == nil || prior.NonInheritingFile || prior.InheritedParent != nil || prior.PriorOwnedDeny != nil || !prior.Owned || receipt.BaselineExactCount != 1 ||
		!win32.SameDOSPath(prior.Path, receipt.Path) || prior.FileIdentity != receipt.FileIdentity || !strings.EqualFold(prior.OwnerSID, receipt.OwnerSID) ||
		prior.AppliedDACLControl != receipt.DACLControl || receipt.AppliedDACLControl != receipt.DACLControl || receipt.BaselineDACLSHA256 != receipt.AppliedDACLSHA256 {
		return fmt.Errorf("acl: borrowed historical deny has invalid prior receipt evidence")
	}
	if err := validateACEReceipt(*prior); err != nil {
		return err
	}
	if !isInheritableWriteDeny(prior.RawACE) {
		return fmt.Errorf("acl: prior receipt must contain an inheritable write deny")
	}
	expected := prior.RawACE
	if receipt.NonInheritingFile {
		expected = nonInheritingACE(expected)
	} else if receipt.DACLControl&windows.SE_DACL_PROTECTED != 0 {
		return fmt.Errorf("acl: borrowed directory deny requires an unprotected DACL")
	}
	if !bytes.Equal(expected, receipt.RawACE) {
		return fmt.Errorf("acl: borrowed historical deny does not match its prior receipt")
	}
	return nil
}

func matchesReceiptBaseline(before daclSnapshot, receipt ACEReceipt) bool {
	hash := daclSnapshotSHA256(before)
	return hash == receipt.BaselineDACLSHA256 || (receipt.InheritedParent != nil && hash == receipt.InheritedParent.ObservedChildSHA256)
}

func expectedReceiptPostimage(object managedObject, before daclSnapshot, receipt ACEReceipt) (daclSnapshot, error) {
	expected := before
	if source := receipt.InheritedParent; source != nil {
		if !object.directory {
			return daclSnapshot{}, fmt.Errorf("acl: projected inheritance requires a directory at %s", object.path)
		}
		parent, err := readInheritanceParent(object.path)
		if err != nil {
			return daclSnapshot{}, err
		}
		if parent.identity != source.FileIdentity || parent.ownerSID != source.OwnerSID || daclSnapshotSHA256(parent) != source.DACLSHA256 {
			return daclSnapshot{}, fmt.Errorf("acl: parent DACL changed for receipt path %s", object.path)
		}
		expected, err = projectParentGrant(before, parent, parentGrantForDeny(receipt.RawACE))
		if err != nil {
			return daclSnapshot{}, fmt.Errorf("acl: predict inherited parent grant on %s: %w", object.path, err)
		}
		if daclSnapshotSHA256(expected) != receipt.BaselineDACLSHA256 {
			return daclSnapshot{}, fmt.Errorf("acl: projected DACL baseline changed for receipt path %s", object.path)
		}
	}
	expected = spliceReceiptACE(expected, receipt)
	if daclSnapshotSHA256(expected) != receipt.AppliedDACLSHA256 {
		return daclSnapshot{}, fmt.Errorf("acl: predicted postimage changed for receipt path %s", object.path)
	}
	return expected, nil
}

func spliceReceiptACE(baseline daclSnapshot, receipt ACEReceipt) daclSnapshot {
	baseline.aces = insertCanonicalACE(baseline.aces, receipt.RawACE)
	baseline.daclControl = receipt.AppliedDACLControl
	return baseline
}
