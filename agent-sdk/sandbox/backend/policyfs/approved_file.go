package policyfs

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
)

// Recheck the spelling that was approved, then operate through anchored
// handles on the frozen physical path, never through a mutable alias.
func approvedTarget(path string, files map[string]string) (string, error) {
	physical, ok := files[path]
	if !ok || !filepath.IsAbs(physical) {
		return "", permissionError("edit", "file is outside this approval")
	}
	target, err := fsboundary.ResolvePath(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err != nil || target != physical {
		return "", permissionError("edit", "file target changed since approval")
	}
	return target, nil
}

func (f *policyFileSystem) writePhysicalFile(path string, data []byte, perm os.FileMode) error {
	file, err := f.openRegularPhysicalFile(path, os.O_WRONLY|os.O_CREATE, perm)
	if err != nil {
		return err
	}
	if err = file.Truncate(0); err == nil {
		_, err = file.Write(data)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
