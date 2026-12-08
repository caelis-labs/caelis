package windows

import "github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"

// PowerShellExecutable returns the interpreter path for the supplied working trees.
func PowerShellExecutable(workdirs ...string) (string, error) {
	return winps.Executable(workdirs...)
}
