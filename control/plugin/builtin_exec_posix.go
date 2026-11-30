//go:build darwin || linux

package plugin

import "golang.org/x/sys/unix"

func builtinExecutable(path string) bool {
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil
}
