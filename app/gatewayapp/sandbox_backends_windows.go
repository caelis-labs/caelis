//go:build windows

package gatewayapp

import (
	"log/slog"
	"sync"

	_ "github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/mxc"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/windows"
)

var windowsHostProbe sync.Once

func probeNativeSandboxHost(log *slog.Logger) {
	windowsHostProbe.Do(func() {
		var probes sync.WaitGroup
		probes.Go(func() {
			if err := mxc.Probe(); err != nil {
				log.Debug("Windows MXC host probe unavailable", "error", err)
			}
		})
		probes.Go(func() {
			if err := windows.Probe(); err != nil {
				log.Warn("Windows restricted token host probe unavailable", "error", err)
			}
		})
		probes.Wait()
	})
}
