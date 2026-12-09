//go:build !windows

package runtime

func runRuntimeSandboxTestHelper([]string) (int, bool) { return 0, false }
