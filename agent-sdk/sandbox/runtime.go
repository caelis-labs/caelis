package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

func RegisterBackendFactory(factory BackendFactory) error {
	if factory == nil {
		return fmt.Errorf("ports/sandbox: backend factory is required")
	}
	backend := Backend(strings.TrimSpace(string(factory.Backend())))
	if backend == "" {
		return fmt.Errorf("ports/sandbox: backend factory must declare a backend")
	}
	backendFactoriesMu.Lock()
	defer backendFactoriesMu.Unlock()
	if _, exists := backendFactories[backend]; exists {
		return fmt.Errorf("ports/sandbox: duplicated backend factory %q", backend)
	}
	backendFactories[backend] = factory
	backendFactoryOrder = append(backendFactoryOrder, backend)
	return nil
}

func RegisterBuiltInBackendFactory(factory BackendFactory) {
	if err := RegisterBackendFactory(factory); err != nil {
		backendFactoriesMu.Lock()
		backendRegistrationErrs = append(backendRegistrationErrs, err)
		backendFactoriesMu.Unlock()
	}
}

func backendRegistrationError() error {
	backendFactoriesMu.RLock()
	errs := append([]error(nil), backendRegistrationErrs...)
	backendFactoriesMu.RUnlock()
	return errors.Join(errs...)
}

func New(cfg Config) (Runtime, error) {
	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.BaseEnv == nil {
		cfg.BaseEnv = os.Environ()
	}
	requested := cfg.RequestedBackend
	build := buildRegisteredRuntime
	if cfg.ResourceLimits != nil {
		if requested != "" || len(cfg.BackendCandidates) == 0 {
			return buildResourceLimitedRuntime(requested, cfg)
		}
		if len(cfg.BackendCandidates) == 1 {
			return buildResourceLimitedRuntime(cfg.BackendCandidates[0], cfg)
		}
		build = buildResourceLimitedRuntime
	}
	rt := &compositeRuntime{
		backends: map[Backend]Runtime{},
		status:   Status{RequestedBackend: requested},
	}
	if cfg.ResourceLimits == nil {
		hostRuntime, err := buildRegisteredRuntime(BackendHost, cfg)
		if err != nil {
			return nil, err
		}
		rt.host = hostRuntime
		rt.backends[BackendHost] = hostRuntime
	}
	if requested == BackendHost {
		rt.status.ResolvedBackend = BackendHost
		return rt, nil
	}

	candidates, err := candidateBackends(cfg)
	if err != nil {
		_ = rt.Close()
		return nil, err
	}
	if len(candidates) == 0 {
		_ = rt.Close()
		return nil, &BackendUnavailableError{
			RepairHint: fallbackInstallHint(cfg),
			Err:        errors.New("no sandbox backend selected"),
		}
	}
	var failures []string
	for _, candidate := range candidates {
		backendRuntime, buildErr := build(candidate, cfg)
		if buildErr != nil {
			if candidate == BackendWindowsMXC && errorcode.CodeOf(buildErr) != errorcode.Unavailable {
				_ = rt.Close()
				return nil, &BackendUnavailableError{Backend: candidate, Err: buildErr}
			}
			failures = append(failures, fmt.Sprintf("%s: %v", candidate, buildErr))
			continue
		}
		rt.sandbox = backendRuntime
		rt.backends[candidate] = backendRuntime
		rt.status.ResolvedBackend = candidate
		rt.status.FallbackReason = strings.Join(failures, "; ")
		if len(failures) > 0 {
			rt.status.FallbackInstallHint = fallbackInstallHint(cfg)
		}
		return rt, nil
	}

	_ = rt.Close()
	failedBackend := requested
	if failedBackend == "" && len(candidates) == 1 {
		failedBackend = candidates[0]
	}
	return nil, &BackendUnavailableError{
		Backend:    failedBackend,
		RepairHint: fallbackInstallHint(cfg),
		Err:        errors.New(strings.Join(failures, "; ")),
	}
}

func buildResourceLimitedRuntime(backend Backend, cfg Config) (Runtime, error) {
	if cfg.ResourceLimits.ReadPaths != nil && backend != BackendSeatbelt && backend != BackendBwrap {
		return nil, fmt.Errorf("sandbox: mandatory read limits require Seatbelt or Bubblewrap")
	}
	switch backend {
	case BackendSeatbelt, BackendBwrap, BackendWindows, BackendWindowsMXC:
		return buildRegisteredRuntime(backend, cfg)
	default:
		return nil, fmt.Errorf("sandbox: mandatory resource limits require Seatbelt, Bubblewrap, or Windows")
	}
}

func NormalizeConfig(cfg Config) Config {
	cfg = CloneConfig(cfg)
	cfg.CWD = strings.TrimSpace(cfg.CWD)
	if cfg.CWD == "" {
		if cwd, err := os.Getwd(); err == nil {
			cfg.CWD = cwd
		}
	}
	if cfg.CWD != "" {
		if abs, err := filepath.Abs(cfg.CWD); err == nil {
			cfg.CWD = abs
		}
	}
	cfg.RequestedBackend = CanonicalBackend(cfg.RequestedBackend)
	cfg.HelperPath = strings.TrimSpace(cfg.HelperPath)
	cfg.StateDir = strings.TrimSpace(cfg.StateDir)
	if cfg.StateDir != "" {
		if abs, err := filepath.Abs(cfg.StateDir); err == nil {
			cfg.StateDir = abs
		}
	}
	cfg.HostAuthorityDir = strings.TrimSpace(cfg.HostAuthorityDir)
	if cfg.HostAuthorityDir != "" {
		if abs, err := filepath.Abs(cfg.HostAuthorityDir); err == nil {
			cfg.HostAuthorityDir = abs
		}
	}
	cfg.WritableRoots = normalizeStringSlice(cfg.WritableRoots)
	cfg.ReadOnlySubpaths = normalizeStringSlice(cfg.ReadOnlySubpaths)
	cfg.BackendCandidates = normalizeBackendCandidates(cfg.BackendCandidates)
	cfg.FallbackInstallHint = strings.TrimSpace(cfg.FallbackInstallHint)
	return cfg
}

func buildRegisteredRuntime(backend Backend, cfg Config) (Runtime, error) {
	backendFactoriesMu.RLock()
	factory, ok := backendFactories[backend]
	backendFactoriesMu.RUnlock()
	if !ok {
		if err := backendRegistrationError(); err != nil {
			return nil, fmt.Errorf("ports/sandbox: backend %q is not registered: %w", backend, err)
		}
		return nil, errorcode.New(errorcode.Unavailable, fmt.Sprintf("ports/sandbox: backend %q is not registered", backend))
	}
	runtime, err := factory.Build(cfg)
	if err != nil {
		return nil, err
	}
	if runtime == nil {
		return nil, fmt.Errorf("ports/sandbox: backend %q returned a nil runtime", backend)
	}
	return runtime, nil
}

func candidateBackends(cfg Config) ([]Backend, error) {
	requested := CanonicalBackend(cfg.RequestedBackend)
	if requested != "" {
		return []Backend{requested}, nil
	}
	if len(cfg.BackendCandidates) > 0 {
		return normalizeBackendCandidates(cfg.BackendCandidates), nil
	}
	backendFactoriesMu.RLock()
	order := append([]Backend(nil), backendFactoryOrder...)
	factories := make(map[Backend]BackendFactory, len(backendFactories))
	for backend, factory := range backendFactories {
		factories[backend] = factory
	}
	backendFactoriesMu.RUnlock()
	var out []Backend
	seen := map[Backend]struct{}{}
	for _, backend := range order {
		if backend == "" || backend == BackendHost {
			continue
		}
		if _, ok := factories[backend]; !ok {
			continue
		}
		if _, ok := seen[backend]; ok {
			continue
		}
		seen[backend] = struct{}{}
		out = append(out, backend)
	}
	return out, nil
}

func fallbackInstallHint(cfg Config) string {
	if hint := strings.TrimSpace(cfg.FallbackInstallHint); hint != "" {
		return hint
	}
	return "Install or enable the required sandbox backend for this environment, then retry."
}

func normalizeStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
