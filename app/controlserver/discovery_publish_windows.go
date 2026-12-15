//go:build windows

package controlserver

import "github.com/caelis-labs/caelis/platform/atomicfile"

func replaceDiscoveryFile(source string, target string) error {
	return atomicfile.ReplaceWriteThrough(source, target)
}
