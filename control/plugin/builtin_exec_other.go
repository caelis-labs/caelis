//go:build !darwin && !linux

package plugin

// Windows does not use POSIX execute permissions. Other targets have no
// embedded package.
func builtinExecutable(string) bool { return true }
