package file

import (
	"context"
	"io"
	"os"

	"github.com/caelis-labs/caelis/platform/filelock"
)

func acquireOwnerLock(ctx context.Context, root *os.Root, path string) (io.Closer, error) {
	file, err := root.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := validateOpenedRegular(root, path, file); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	lock, err := filelock.AcquireFile(ctx, file)
	if err != nil {
		return nil, err
	}
	// A different file could have taken this path while we waited.
	if err := validateOpenedRegular(root, path, file); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}
