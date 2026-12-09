//go:build !windows

package gatewayapp

import "log/slog"

func probeNativeSandboxHost(*slog.Logger) {}
