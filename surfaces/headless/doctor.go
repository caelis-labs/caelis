package headless

import (
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/surfaces/internal/promptview"
)

// FormatDoctorReport renders the diagnostic report for a terminal without the TUI.
func FormatDoctorReport(status controlstatus.StatusSnapshot, repair *controlprompt.SandboxDoctorRepair) string {
	return promptview.FormatDoctorReport(status, repair)
}
