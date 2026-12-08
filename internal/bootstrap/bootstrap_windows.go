//go:build windows

package bootstrap

import (
	"os"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/mxc"
	windowssandbox "github.com/caelis-labs/caelis/agent-sdk/sandbox/windows"
)

func MaybeRunInternalHelper(args []string) bool {
	if code, handled := mxc.RunHelper(args); handled {
		os.Exit(code)
	}
	return windowssandbox.MaybeRunInternalHelper(args)
}
