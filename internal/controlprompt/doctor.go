package controlprompt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/google/uuid"
)

// DoctorResult retains the repair outcome if final diagnostics fail.
type DoctorResult struct {
	Status controlstatus.StatusSnapshot
	Repair *SandboxDoctorRepair
}

// SandboxDoctorRepair describes the Host command and its verified probe scope.
type SandboxDoctorRepair struct {
	Outcome     string `json:"outcome"`
	OperationID string `json:"operation_id,omitempty"`
	ProbeScope  string `json:"probe_scope,omitempty"`
	ProbePath   string `json:"probe_path,omitempty"`
	Detail      string `json:"detail"`
}

// RunDoctor diagnoses one target. A Host with addressed Windows repair probes
// access even when cached checks report no required work.
func RunDoctor(ctx context.Context, status appserver.StatusClient, config appserver.ConfigurationClient, target appserver.StatusRequest, progress func(string)) (DoctorResult, error) {
	var report DoctorResult
	if status == nil {
		return report, errors.New("doctor: status client is unavailable")
	}
	target.IncludeDiagnostics = true
	if target.SessionID != "" {
		target.WorkspaceKey = ""
		target.CWD = ""
	}
	before, err := status.SessionStatus(ctx, target)
	if err != nil {
		return report, err
	}
	report.Status = before
	setup := controlstatus.SandboxSetupViewFromStatus(before)
	if !setup.IsWindows {
		return report, nil
	}
	if config == nil {
		return report, errors.New("doctor: configuration client is unavailable")
	}
	request := appserver.SandboxRequest{
		WriteBase: appserver.WriteBase{
			OperationID:      "sandbox-doctor-" + uuid.NewString(),
			ExpectedRevision: &before.Configuration.Revision,
		},
		RepairSessionID: target.SessionID,
	}
	if target.SessionID == "" {
		request.RepairWorkspace = &session.WorkspaceRef{Key: target.WorkspaceKey, CWD: target.CWD}
	}
	if progress != nil && setup.RecoveryRequiresElevation {
		progress("Windows needs administrator approval to repair sandbox access (UAC).")
	}
	receipt, err := config.RepairSandbox(ctx, request)
	if receipt.Outcome == "" && errorcode.Is(err, errorcode.Unsupported) {
		if setup.AnyRequired {
			report.Status.Diagnostics.Warnings = append(slices.Clone(before.Diagnostics.Warnings),
				"Upgrade the Control Host to repair this Windows sandbox.")
		}
		return report, nil
	}
	repair := &SandboxDoctorRepair{Outcome: string(receipt.Outcome), OperationID: request.OperationID}
	report.Repair = repair
	if proof := receipt.SandboxRepair; proof != nil && proof.Path != "" {
		switch proof.Scope {
		case "workspace":
			repair.Detail = fmt.Sprintf("Windows sandbox workspace write verified in %s.", proof.Path)
		case "scratch":
			repair.Detail = fmt.Sprintf("Windows sandbox scratch write verified in %s. Workspace writes are restricted by policy.", proof.Path)
		}
		if repair.Detail != "" {
			repair.ProbeScope = proof.Scope
			repair.ProbePath = proof.Path
		}
	}
	if err != nil || receipt.Outcome != appserver.OutcomeCommitted {
		if err == nil {
			err = fmt.Errorf("sandbox repair outcome %q: %s", receipt.Outcome, receipt.Detail)
		}
		if repair.Outcome == "" {
			repair.Outcome = "unknown"
		}
		if errorcode.Is(err, errorcode.PermissionDenied) && (receipt.Outcome == "" || receipt.Outcome == appserver.OutcomeRejected) {
			err = &friendlyCommandError{text: "The Control Host denied sandbox verification. Run doctor from a trusted project with permission to repair its sandbox.", cause: err}
		}
		if repair.Detail != "" {
			err = fmt.Errorf("%s %w", repair.Detail, err)
		}
		repair.Detail = err.Error()
		return report, &appserver.CommandReceiptError{Receipt: receipt, Err: err}
	}
	if repair.ProbeScope == "" {
		repair.Detail = "Windows sandbox repair returned no valid verification result."
		return report, &appserver.CommandReceiptError{Receipt: receipt, Err: errors.New(repair.Detail)}
	}
	after, err := status.SessionStatus(ctx, target)
	if err != nil {
		return report, &appserver.CommandReceiptError{Receipt: receipt, Err: fmt.Errorf("%s Reading final diagnostics: %w", repair.Detail, err)}
	}
	report.Status = after
	if controlstatus.SandboxSetupViewFromStatus(after).AnyRequired {
		repair.Detail += " Current setup still requires attention."
		return report, &appserver.CommandReceiptError{Receipt: receipt, Err: errors.New(repair.Detail)}
	}
	workspace, _ := after.SandboxStatus.Setup.Check("workspace")
	if preserved := workspace.Details["historical_denies_preserved"]; preserved != "" {
		repair.Detail += fmt.Sprintf(" Existing write denies at %s remain under external management.", strings.ReplaceAll(preserved, "\n", ", "))
	}
	return report, nil
}
