package configstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/platform/atomicfile"
)

// ErrConfigurationRevisionConflict identifies a compare-and-save request that
// observed a different persisted configuration revision.
var ErrConfigurationRevisionConflict = errors.New("gatewayapp: configuration revision conflict")

// ConfigurationRevisionConflict reports the expected and persisted revisions
// for a failed compare-and-save operation.
type ConfigurationRevisionConflict struct {
	Expected uint64
	Actual   uint64
}

func (e *ConfigurationRevisionConflict) Error() string {
	if e == nil {
		return ErrConfigurationRevisionConflict.Error()
	}
	return fmt.Sprintf("%s: expected %d, actual %d", ErrConfigurationRevisionConflict, e.Expected, e.Actual)
}

func (e *ConfigurationRevisionConflict) Is(target error) bool {
	return target == ErrConfigurationRevisionConflict
}

type MarketplaceConfig = plugin.MarketplaceConfig
type PluginConfig = plugin.Config

type SandboxConfig struct {
	RequestedType    string   `json:"requested_type,omitempty"`
	HelperPath       string   `json:"helper_path,omitempty"`
	WritableRoots    []string `json:"writable_roots,omitempty"`
	ReadOnlySubpaths []string `json:"read_only_subpaths,omitempty"`
	NetworkEnabled   *bool    `json:"network_enabled,omitempty"`
}

type RuntimeConfig struct {
	ApprovalMode  string `json:"approval_mode,omitempty"`
	PolicyProfile string `json:"policy_profile,omitempty"`
}

// PersistedModelConfig is the current provider infrastructure shape. Provider
// endpoints are deliberately named separately from product ModelProfiles.
type PersistedModelConfig struct {
	// DefaultAlias and DefaultID are decoded only to promote older v2 records
	// into ModelProfiles' single default selection. Normalize clears them
	// before current documents are persisted.
	DefaultAlias      string                               `json:"default_alias,omitempty"`
	DefaultID         string                               `json:"default_model_id,omitempty"`
	DefaultEffort     string                               `json:"-"`
	DefaultFastMode   bool                                 `json:"-"`
	ProviderEndpoints []modelconfig.ProviderEndpointConfig `json:"provider_endpoints,omitempty"`
	Configs           []modelconfig.Config                 `json:"configs,omitempty"`
}

// Store reads and replaces one config.json. Its path is fixed at construction.
type Store struct {
	path           string
	catalog        *modelcatalog.Store
	migrationMu    sync.RWMutex
	migration      MigrationReport
	backupWriteOps AtomicWriteOps

	// WriteOps overrides filesystem operations for fault injection. AfterSave
	// runs after the lock is released, including on committed durability errors.
	// Configure these before sharing the Store.
	WriteOps  AtomicWriteOps
	AfterSave func()
}

// New opens the configuration location under root. An empty root disables persistence.
func New(root string) *Store {
	return NewWithCatalog(root, nil)
}

// NewWithCatalog opens the configuration location under root and snapshots catalog
// for strictly offline restoration of omitted model capabilities during loads
// and saves. When catalog is nil, Store lazily reads root's local
// models-dev-cache.json without performing any network I/O.
func NewWithCatalog(root string, catalog *modelcatalog.Store) *Store {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	if catalog == nil {
		catalog = modelcatalog.NewStore(modelcatalog.StoreOptions{
			CachePath:     modelcatalog.DefaultCachePath(root),
			DisableRemote: true,
		})
	} else {
		// A late catalog refresh must not change a frozen placement at the
		// same configuration revision. Reopen to adopt newly cached metadata.
		catalog = catalog.OfflineSnapshot()
	}
	return &Store{
		path:    filepath.Join(root, "config.json"),
		catalog: catalog,
	}
}

// Path returns the configured file path.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// MigrationReport returns a detached report for the legacy conversion most
// recently observed by this Store. The report is process-local operational
// state and is not persisted in AppConfig.
func (s *Store) MigrationReport() MigrationReport {
	if s == nil {
		return MigrationReport{}
	}
	s.migrationMu.RLock()
	defer s.migrationMu.RUnlock()
	return cloneMigrationReport(s.migration)
}

// LoadForUpdate checks the caller's expected revision before preparation
// or external effects. A nil expectation allows the latest document. This
// read does not reserve the revision: CompareAndSave checks it under lock.
func (s *Store) LoadForUpdate(ctx context.Context, expected *uint64) (AppConfig, error) {
	if s == nil {
		return AppConfig{}, errors.New("gatewayapp: app config store unavailable")
	}
	doc, err := s.LoadContext(ctx)
	if err == nil && expected != nil && doc.ConfigurationRevision != *expected {
		err = &ConfigurationRevisionConflict{Expected: *expected, Actual: doc.ConfigurationRevision}
	}
	return doc, err
}

// AtomicWriteOps overrides individual filesystem operations for fault tests.
// A nil field uses the platform implementation.
type AtomicWriteOps struct {
	CreateTemp func(string, string) (*os.File, error)
	SyncFile   func(*os.File) error
	Rename     func(string, string) error
	Chmod      func(string, os.FileMode) error
	FsyncDir   func(string) error
}

// CommittedWriteError reports a write failure after the destination file has
// already been replaced. Callers must roll forward from the new file instead
// of restoring state that the file now references.
type CommittedWriteError struct {
	err error
}

func (e *CommittedWriteError) Error() string {
	if e == nil || e.err == nil {
		return "committed write failed"
	}
	return e.err.Error()
}

func (e *CommittedWriteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// WriteCommitted reports whether err represents a failure after the write's
// commit point. It remains true through ordinary wrapping and errors.Join.
func WriteCommitted(err error) bool {
	var committed *CommittedWriteError
	return errors.As(err, &committed)
}

// MarkWriteCommitted classifies an error produced after a caller-owned commit
// point so higher layers roll forward instead of reporting a rejected write.
func MarkWriteCommitted(err error) error {
	if err == nil || WriteCommitted(err) {
		return err
	}
	return &CommittedWriteError{err: err}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode, ops AtomicWriteOps) error {
	if ops.CreateTemp == nil {
		ops.CreateTemp = os.CreateTemp
	}
	if ops.SyncFile == nil {
		ops.SyncFile = func(file *os.File) error {
			return file.Sync()
		}
	}
	if ops.Rename == nil {
		ops.Rename = atomicfile.Replace
	}
	if ops.Chmod == nil {
		ops.Chmod = os.Chmod
	}
	if ops.FsyncDir == nil {
		ops.FsyncDir = syncDir
	}
	dir := filepath.Dir(path)
	tmp, err := ops.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := ops.SyncFile(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ops.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if err := ops.Rename(tmpPath, path); err != nil {
		// Never fall back to an in-place truncate-and-write. A failed atomic
		// replacement must leave the previous canonical document intact so
		// credential retirement recovery always has a readable reachability
		// source after abrupt process termination.
		return err
	}
	committed = true
	if err := ops.Chmod(path, perm); err != nil {
		return MarkWriteCommitted(err)
	}
	if err := ops.FsyncDir(dir); err != nil {
		return MarkWriteCommitted(err)
	}
	return nil
}

// Keep endpoint-owned fields on one endpoint. Explicit records come before
// inline records extracted from older model entries. Current-schema input
// has already been checked for conflicts before this normalization.
func normalizePersistedModelsForSave(models PersistedModelConfig) PersistedModelConfig {
	return normalizePersistedModelsForSaveWithCatalog(models, nil)
}

func normalizePersistedModelsForSaveWithCatalog(models PersistedModelConfig, catalog *modelcatalog.Store) PersistedModelConfig {
	rawEndpoints, rawConfigs := models.ProviderEndpoints, models.Configs
	models.ProviderEndpoints = nil
	models.Configs = nil
	endpointIDs := make(map[string]struct{}, len(rawEndpoints))
	addEndpoint := func(raw modelconfig.ProviderEndpointConfig) {
		endpoint := modelconfig.SanitizePersistedProviderEndpoint(raw)
		if endpoint.ID != "" && !recordIdentityExists(endpointIDs, endpoint.ID) {
			models.ProviderEndpoints = append(models.ProviderEndpoints, endpoint)
		}
	}
	for _, endpoint := range rawEndpoints {
		addEndpoint(endpoint)
	}
	modelIDs := make(map[string]struct{}, len(rawConfigs))
	for _, raw := range rawConfigs {
		cfg := restoreSavedModel(raw, rawEndpoints, catalog, modelconfig.RestoreSavedCapabilitiesWithCatalog)
		if modelconfig.ConfigCarriesProviderEndpointFields(cfg) {
			addEndpoint(modelconfig.ProviderEndpointFromConfig(cfg))
		}
		cfg = modelconfig.SanitizePersistedConfig(cfg)
		if cfg.ID != "" && !recordIdentityExists(modelIDs, cfg.ID) {
			models.Configs = append(models.Configs, cfg)
		}
	}
	return models
}

// Resolve omitted capabilities against the original endpoint and optional
// offline catalog without copying endpoint connection fields into the model
// record or prematurely treating an unmerged empty BaseURL as official.
func restoreSavedModel(raw modelconfig.Config, endpoints []modelconfig.ProviderEndpointConfig, catalog *modelcatalog.Store, restore func(*modelcatalog.Store, modelconfig.Config) modelconfig.Config) modelconfig.Config {
	configured := raw
	for _, endpoint := range endpoints {
		if strings.EqualFold(strings.TrimSpace(endpoint.ID), strings.TrimSpace(raw.ProviderEndpointID)) && strings.TrimSpace(endpoint.ID) != "" {
			configured = modelconfig.ApplyProviderEndpoint(raw, endpoint)
			break
		}
	}
	configured = restore(catalog, configured)
	raw.CatalogFallback, raw.ReasoningEffort = configured.CatalogFallback, configured.ReasoningEffort
	raw.ContextWindowTokens, raw.MaxInputTokens = configured.ContextWindowTokens, configured.MaxInputTokens
	raw.MaxOutputTok, raw.MaxOutputLimit = configured.MaxOutputTok, configured.MaxOutputLimit
	raw.ImageInput, raw.AudioInput, raw.ReasoningMode = configured.ImageInput, configured.AudioInput, configured.ReasoningMode
	raw.ReasoningLevels, raw.DefaultReasoningEffort, raw.SpeedModes = configured.ReasoningLevels, configured.DefaultReasoningEffort, configured.SpeedModes
	return raw
}

// NormalizeBackend resolves one explicitly selected product sandbox backend.
func NormalizeBackend(backend string) (string, error) {
	switch normalized := sandbox.CanonicalBackend(sandbox.Backend(backend)); normalized {
	case "":
		return "auto", nil
	case sandbox.BackendHost, sandbox.BackendSeatbelt, sandbox.BackendBwrap, sandbox.BackendWindows, sandbox.BackendWindowsMXC:
		return string(normalized), nil
	default:
		return "", fmt.Errorf("gatewayapp: unknown sandbox backend %q", backend)
	}
}

func NormalizeSandboxConfig(cfg SandboxConfig) SandboxConfig {
	cfg.RequestedType = strings.ToLower(strings.TrimSpace(cfg.RequestedType))
	cfg.HelperPath = strings.TrimSpace(cfg.HelperPath)
	cfg.WritableRoots = DedupeStrings(cfg.WritableRoots)
	cfg.ReadOnlySubpaths = DedupeStrings(cfg.ReadOnlySubpaths)
	if cfg.NetworkEnabled != nil {
		value := *cfg.NetworkEnabled
		cfg.NetworkEnabled = &value
	}
	return cfg
}

func NormalizeRuntimeConfig(cfg RuntimeConfig) RuntimeConfig {
	cfg.ApprovalMode, _ = normalizeApprovalMode(cfg.ApprovalMode)
	cfg.PolicyProfile = policyapi.NormalizeProfileName(cfg.PolicyProfile)
	return cfg
}

func normalizeApprovalMode(mode string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "manual":
		return "manual", true
	case "", "auto", "auto-review", "auto_review", "autoreview", "default", "plan", "full_control", "full_access":
		return "auto-review", true
	default:
		return "auto-review", false
	}
}

func DefaultSandboxConfig(cfg SandboxConfig) SandboxConfig {
	cfg = NormalizeSandboxConfig(cfg)
	if cfg.NetworkEnabled == nil {
		cfg.NetworkEnabled = boolPtr(true)
	}
	return cfg
}

func SandboxNetworkEnabled(cfg SandboxConfig) bool {
	cfg = NormalizeSandboxConfig(cfg)
	if cfg.NetworkEnabled == nil {
		return true
	}
	return *cfg.NetworkEnabled
}

func boolPtr(value bool) *bool {
	return &value
}

func DedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
