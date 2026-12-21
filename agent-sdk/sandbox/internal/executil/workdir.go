package executil

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// ValidateCommandWorkDir reports an invalid explicit directory before starting
// a local process. The actual launch still determines whether it can enter it.
func ValidateCommandWorkDir(dir string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	if err == nil && !info.IsDir() {
		return commandWorkDirError(dir, "is not a directory", syscall.ENOTDIR)
	}
	return invalidCommandWorkDir(dir, err)
}

// CommandWorkDirStartError attributes a failed launch to the directory when
// Go reports chdir or a fresh check confirms that the directory disappeared.
// Unix fork/exec errors alone do not distinguish chdir from exec failures.
func CommandWorkDirStartError(dir string, err error) error {
	var pathErr *os.PathError
	if dir == "" || !errors.As(err, &pathErr) {
		return err
	}
	switch pathErr.Op {
	case "chdir":
		if dirErr := invalidCommandWorkDir(dir, err); dirErr != nil {
			return dirErr
		}
	case "fork/exec":
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			if dirErr := ValidateCommandWorkDir(dir); dirErr != nil {
				return errorcode.Wrap(errorcode.InvalidArgument, dirErr.Error(), err)
			}
		}
	}
	return err
}

func invalidCommandWorkDir(dir string, err error) error {
	var reason string
	switch {
	case errors.Is(err, os.ErrNotExist):
		reason = "does not exist"
	case errors.Is(err, syscall.ENOTDIR):
		reason = "is not a directory"
	default:
		return nil
	}
	return commandWorkDirError(dir, reason, err)
}

func commandWorkDirError(dir, reason string, err error) error {
	return errorcode.Wrap(errorcode.InvalidArgument, fmt.Sprintf("Working directory %q %s. Command did not start.", dir, reason), err)
}
