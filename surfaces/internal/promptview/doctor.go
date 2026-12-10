package promptview

import (
	"fmt"
	"strings"

	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

// FormatDoctorReport renders one diagnosis from the observed status and repair receipt.
func FormatDoctorReport(status controlstatus.StatusSnapshot, repair *controlprompt.SandboxDoctorRepair) string {
	var checks, issues []string
	model := status.ModelStatus
	switch {
	case model.MissingAPIKey:
		issues = append(issues, "Model · API key missing. Run /connect to update the credentials.")
	case firstNonEmpty(model.Provider, model.Name, model.Display, model.Alias) == "":
		issues = append(issues, "Model · No model configured. Run /connect to select one.")
	default:
		name := firstNonEmpty(model.Name, model.Display, model.Alias)
		checks = append(checks, "Model     "+joinNonEmpty([]string{model.Provider, name}, " / "))
	}
	if status.Session.ID != "" && strings.TrimSpace(status.Session.StoreDir) == "" {
		issues = append(issues, "Session · Storage path unavailable. Check the Control Host storage configuration.")
	}
	sandbox := status.SandboxStatus
	setup := controlstatus.SandboxSetupViewFromStatus(status)
	blocker := firstNonEmpty(setup.Blocker(), sandboxRepairBlocker(status))
	verified := repair != nil && repair.Outcome == "committed" && (repair.ProbeScope == "workspace" || repair.ProbeScope == "scratch")
	incomplete := !sandbox.IsolationIntact() && !verified
	switch {
	case blocker != "":
		line := "Sandbox · " + blocker
		if hint := strings.TrimSpace(sandbox.InstallHint); hint != "" && hint != blocker {
			line += "\n  " + hint
		}
		issues = append(issues, line)
	case sandbox.FullAccessMode:
		issues = append(issues, "Sandbox · Full access is enabled. Commands can run on the host.")
	case sandbox.HostExecution || strings.EqualFold(sandbox.Route, "host") || strings.EqualFold(sandbox.ResolvedBackend, "host"):
		issues = append(issues, "Sandbox · Commands run on the host. Select an isolated backend if needed.")
	case verified:
		proof := "workspace write verified"
		if repair.ProbeScope == "scratch" {
			proof = "scratch write verified; workspace writes restricted by policy"
		}
		checks = append(checks, "Sandbox   "+joinNonEmpty([]string{sandbox.ResolvedBackend, proof}, " · "))
		workspace, _ := sandbox.Setup.Check("workspace")
		if paths := workspace.Details["historical_denies_preserved"]; paths != "" {
			issues = append(issues, "Access policy · Existing write denies at "+strings.ReplaceAll(paths, "\n", ", ")+" remain under external management.")
		}
	case repair != nil:
		// The request failed before the Host supplied proof.
	case sandbox.IsolationIntact():
		checks = append(checks, "Sandbox   "+sandbox.ResolvedBackend)
	default:
		checks = append(checks, "Sandbox   Not probed")
	}
	if repair != nil && !verified && repair.Detail != "" {
		issues = append(issues, "Access check · "+repair.Detail)
	}
	seen := make(map[string]bool)
	for _, warning := range status.Diagnostics.Warnings {
		text := strings.TrimSpace(warning)
		if text == "" || seen[text] || (blocker != "" && (text == blocker || text == "Windows sandbox setup error: "+blocker || text == "Windows sandbox workspace setup required: "+blocker || text == sandbox.InstallHint)) ||
			(model.MissingAPIKey && text == "active model configuration is missing an API key") ||
			(sandbox.FullAccessMode && text == "YOLO host escape is active") ||
			(sandbox.HostExecution && text == "sandbox execution is using host route") ||
			(repair != nil && !verified && text == repair.Detail) {
			continue
		}
		seen[text] = true
		if verified && strings.HasPrefix(text, repair.Detail+" ") {
			text = strings.TrimPrefix(text, repair.Detail+" ")
		}
		issues = append(issues, text)
	}
	title := "Doctor"
	if len(issues) == 0 {
		if incomplete {
			title += " · Check incomplete"
		} else {
			title += " · Checks passed"
		}
	}
	if len(issues) == 1 {
		title += " · 1 issue"
	} else if len(issues) > 1 {
		title += fmt.Sprintf(" · %d issues", len(issues))
	}
	sections := []string{title}
	if len(issues) > 0 {
		sections = append(sections, strings.Join(issues, "\n"))
	}
	if len(checks) > 0 {
		sections = append(sections, strings.Join(checks, "\n"))
	}
	return strings.Join(sections, "\n\n")
}
