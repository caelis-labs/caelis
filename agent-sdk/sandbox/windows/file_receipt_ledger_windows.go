//go:build windows

package windows

import (
	"fmt"
	"os"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
)

func storedReceiptEntry(entry acl.Entry, receipt acl.ACEReceipt) acl.Entry {
	if receipt.NonInheritingFile {
		entry.Inherit = false
	}
	return entry
}

func regularFileWriteDeny(path string, entry acl.Entry) bool {
	if entry.Mode != acl.Deny || entry.Rights != acl.Write {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func verifyFileDenyAlias(path string, previous, canonical acl.ACEReceipt) error {
	if previous.FileIdentity != canonical.FileIdentity || previous.OwnerSID != canonical.OwnerSID {
		return fmt.Errorf("impl/sandbox/windows: file deny receipt identity or owner changed for %s", path)
	}
	return acl.VerifyFileReceiptTarget(path, canonical)
}

// The older and new keys may both be present after a downgrade on this path.
// Refuse to choose between them. Other workspaces can still read the ledger.
func checkFileDenyKeys(ledger hostReceiptLedger, path string, entry acl.Entry) error {
	if !regularFileWriteDeny(path, entry) {
		return nil
	}
	entry.Inherit = false
	withoutFlags := storedReceiptEffectKey(path, entry)
	entry.Inherit = true
	withFlags := storedReceiptEffectKey(path, entry)
	var foundWithout, foundWith bool
	for _, record := range ledger.Effects {
		switch storedReceiptEffectKey(record.Path, record.Entry) {
		case withoutFlags:
			foundWithout = true
		case withFlags:
			foundWith = true
		}
	}
	if foundWith && foundWithout {
		return fmt.Errorf("impl/sandbox/windows: conflicting file deny receipt keys for %s", path)
	}
	return nil
}

// migrateFileReceiptEntries repairs the transitional ledger representation
// under the Host lock. Its receipt already binds the actual flags, identity
// and ownership. Only the serialized Entry and key change here.
func migrateFileReceiptEntries(ledger *hostReceiptLedger) (bool, error) {
	if !slices.ContainsFunc(ledger.Effects, func(effect hostReceiptEffect) bool {
		return effect.Entry.Inherit && effect.Receipt.NonInheritingFile
	}) {
		return false, nil
	}
	entries := make(map[string]int, len(ledger.Effects))
	effects := ledger.Effects[:0]
	for _, effect := range ledger.Effects {
		effect.Entry = storedReceiptEntry(effect.Entry, effect.Receipt)
		key := storedReceiptEffectKey(effect.Path, effect.Entry)
		if index, exists := entries[key]; exists {
			other := &effects[index]
			// A shared reference can move only with the same exact receipt.
			// Older hosts may have rewritten the marker on one copy.
			left, right := effect.Receipt, other.Receipt
			left.NonInheritingFile, right.NonInheritingFile = true, true
			if !sameACEReceipt(left, right) {
				return false, fmt.Errorf("impl/sandbox/windows: conflicting transitional file deny receipt keys for %s", effect.Path)
			}
			if err := verifyFileDenyAlias(effect.Path, left, right); err != nil {
				return false, err
			}
			other.Receipt = left
			other.Applied = other.Applied || effect.Applied
			other.References = dedupeSortedStrings(append(other.References, effect.References...))
			continue
		}
		entries[key] = len(effects)
		effects = append(effects, effect)
	}
	ledger.Effects = effects
	return true, nil
}
