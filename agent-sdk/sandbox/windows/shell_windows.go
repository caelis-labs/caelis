package windows

import "github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"

// PowerShellExecutable returns the absolute interpreter path used for Windows command execution.
func PowerShellExecutable() (string, error) {
	return winps.Executable()
}
