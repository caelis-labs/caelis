//go:build windows

package windows

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows/internal/acl"
)

// v2 Hosts rewrite the whole ledger during ordinary runtime use. Keep extended
// evidence in the same authority, keyed by the exact receipt v2 round-trips.
// Write it before publishing a ledger receipt that depends on it. Only that
// receipt can select it after a downgrade. Remove this compatibility storage
// when supported Hosts all preserve the extended receipt fields.
func (r *runtime) receiptRecoveryEvidencePath(receipt acl.ACEReceipt) (string, error) {
	data, err := json.Marshal(v2Receipt(receipt))
	if err != nil {
		return "", err
	}
	return filepath.Join(r.hostReceiptAuthorityRoot, fmt.Sprintf("receipt_evidence_%x.json", sha256.Sum256(data))), nil
}

func v2Receipt(receipt acl.ACEReceipt) acl.ACEReceipt {
	receipt.NonInheritingFile = false
	receipt.InheritedParent = nil
	receipt.PriorOwnedDeny = nil
	return receipt
}

func hasReceiptRecoveryEvidence(receipt acl.ACEReceipt) bool {
	return receipt.NonInheritingFile || receipt.InheritedParent != nil || receipt.PriorOwnedDeny != nil
}

func (r *runtime) readReceiptRecoveryEvidence(receipt acl.ACEReceipt) (acl.ACEReceipt, error) {
	path, err := r.receiptRecoveryEvidencePath(receipt)
	if err != nil {
		return acl.ACEReceipt{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return receipt, nil
	}
	if err != nil {
		return acl.ACEReceipt{}, err
	}
	var recovered acl.ACEReceipt
	if err := json.Unmarshal(data, &recovered); err != nil {
		return acl.ACEReceipt{}, fmt.Errorf("impl/sandbox/windows: decode receipt evidence for %s: %w", receipt.Path, err)
	}
	if !hasReceiptRecoveryEvidence(recovered) || !sameACEReceipt(v2Receipt(recovered), receipt) {
		return acl.ACEReceipt{}, fmt.Errorf("impl/sandbox/windows: recovery evidence does not match Host receipt for %s", receipt.Path)
	}
	return recovered, nil
}

// recoverHostReceipt restores fields only when the selected effect needs them.
// Runtime lease bookkeeping can use the ledger as written by either Host.
func (r *runtime) recoverHostReceipt(effect *hostReceiptEffect) error {
	if effect.Entry.Mode != acl.Deny || effect.Entry.Rights != acl.Write || hasReceiptRecoveryEvidence(effect.Receipt) {
		return nil
	}
	recovered, err := r.readReceiptRecoveryEvidence(effect.Receipt)
	if err != nil {
		return err
	}
	if hasReceiptRecoveryEvidence(recovered) {
		if err := acl.ValidateACEReceiptEntry(recovered, effect.Entry); err != nil {
			return fmt.Errorf("impl/sandbox/windows: recovery evidence for %s is invalid: %w", effect.Path, err)
		}
		effect.Receipt = recovered
	}
	return nil
}

func (r *runtime) persistReceiptRecoveryEvidence(receipt acl.ACEReceipt) error {
	if !hasReceiptRecoveryEvidence(receipt) {
		return nil
	}
	recovered, err := r.readReceiptRecoveryEvidence(v2Receipt(receipt))
	if err != nil {
		return err
	}
	if hasReceiptRecoveryEvidence(recovered) {
		if !sameACEReceipt(recovered, receipt) {
			return fmt.Errorf("impl/sandbox/windows: conflicting recovery evidence for %s", receipt.Path)
		}
		return nil
	}
	path, err := r.receiptRecoveryEvidencePath(receipt)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return persistHostReceiptJSON(path, data, replaceHostReceiptFile)
}
