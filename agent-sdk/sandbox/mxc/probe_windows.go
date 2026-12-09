//go:build windows

package mxc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"golang.org/x/sys/windows"
)

type hostCapabilities struct {
	helper       string
	enumerate    bool
	hostLoopback bool
}

var nativeCapabilities = sync.OnceValues(probeHost)

// Probe detects MXC support once for the executable hosting sandbox runtimes.
func Probe() error {
	_, err := nativeCapabilities()
	return err
}

func probeHost() (hostCapabilities, error) {
	if len(libraryImage) == 0 {
		return hostCapabilities{}, errorcode.New(errorcode.Unavailable, "MXC SDK is not bundled in this build")
	}
	if windows.RtlGetVersion().BuildNumber < 26100 {
		return hostCapabilities{}, errorcode.New(errorcode.Unavailable, "native ProcessContainer is unavailable on this Windows build")
	}
	caps, err := discoverHost()
	if err != nil {
		return hostCapabilities{}, errorcode.Wrap(errorcode.Unavailable, "probe MXC ProcessContainer", err)
	}
	return caps, nil
}

func discoverHost() (hostCapabilities, error) {
	helper, err := os.Executable()
	if err != nil {
		return hostCapabilities{}, err
	}
	if !filepath.IsAbs(helper) {
		return hostCapabilities{}, fmt.Errorf("MXC helper requires an absolute executable path")
	}
	directory, err := os.MkdirTemp("", "caelis-mxc-probe-")
	if err != nil {
		return hostCapabilities{}, err
	}
	defer os.RemoveAll(directory)
	library, err := stageLibrary(directory)
	if err != nil {
		return hostCapabilities{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, helperArgument, "probe", library, "-")
	cmd.Dir = directory
	cmd.SysProcAttr = hiddenConsole()
	raw, err := cmd.Output()
	if err != nil {
		return hostCapabilities{}, err
	}
	var backends []nativeBackend
	if err := json.Unmarshal(raw, &backends); err != nil {
		return hostCapabilities{}, fmt.Errorf("decode MXC discovery response: %w", err)
	}
	for _, backend := range backends {
		if backend.Backend != "processcontainer" {
			continue
		}
		caps := hostCapabilities{helper: helper}
		var denyPaths bool
		for _, value := range backend.Capabilities {
			switch strings.ToLower(strings.ReplaceAll(value, "_", "")) {
			case "filesystemdeniedpaths":
				denyPaths = true
			case "filesystemenumeratepaths":
				caps.enumerate = true
			case "ingresshostloopbackallow":
				caps.hostLoopback = true
			}
		}
		if !denyPaths {
			return hostCapabilities{}, fmt.Errorf("MXC ProcessContainer cannot protect Host state on this host")
		}
		return caps, nil
	}
	return hostCapabilities{}, fmt.Errorf("native PSEC ProcessContainer is unavailable")
}

func stageLibrary(directory string) (string, error) {
	library := filepath.Join(directory, "mxc_ffi.dll")
	if err := os.WriteFile(library, libraryImage, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(directory, "MXC-LICENSE.md"), libraryLicense, 0o600); err != nil {
		return "", err
	}
	return library, nil
}
