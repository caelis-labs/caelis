package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/modelprofile"
	kernelimpl "github.com/caelis-labs/caelis/internal/kernel"
	"github.com/caelis-labs/caelis/internal/version"
)

// modelCatalog is the replaceable part of a lookup. Its default is derived
// from ModelProfiles. Credential resolvers belong to the Runtime and are
// never replaced by catalog refreshes or pinned selection rollback.
type modelCatalog struct {
	configs           map[string]ModelConfig
	providerEndpoints map[string]ProviderEndpointConfig
	contextWindow     int
	defaultID         string
	defaultEffort     string
	defaultFastMode   bool
}

type modelLookup struct {
	mu sync.RWMutex
	modelCatalog
	resolveHTTPClient          func(context.Context, ModelConfig) (*http.Client, error)
	resolveTransportHTTPClient func(context.Context, ModelConfig) (*http.Client, error)
	resolveAPIKey              func(context.Context, string) (string, error)
	catalogStore               *modelcatalog.Store
	pinnedAPIKeys              *runtimeAPIKeySnapshot
}

// newModelLookupFromDocument constructs an isolated candidate from canonical
// persisted configuration. Mutation paths use it before compare-and-save so a
// stale process-local lookup can never overwrite fields written by another
// Host process.
func newModelLookupFromDocument(doc AppConfig, contextWindow int) (*modelLookup, error) {
	return newModelLookupFromDocumentWithCatalog(doc, contextWindow, nil)
}

func newModelLookupFromDocumentWithCatalog(doc AppConfig, contextWindow int, catalog *modelcatalog.Store) (*modelLookup, error) {
	lookup := &modelLookup{
		modelCatalog: modelCatalog{
			configs:           make(map[string]ModelConfig, len(doc.Models.Configs)),
			providerEndpoints: make(map[string]ProviderEndpointConfig, len(doc.Models.ProviderEndpoints)),
			contextWindow:     contextWindow,
		},
		catalogStore: catalog,
	}
	for _, raw := range doc.Models.ProviderEndpoints {
		endpoint := modelconfig.NormalizeProviderEndpoint(raw)
		if endpoint.Provider == "" {
			return nil, fmt.Errorf("gatewayapp: provider is required")
		}
		lookup.providerEndpoints[strings.ToLower(endpoint.ID)] = endpoint
	}
	for _, item := range doc.Models.Configs {
		if _, err := lookup.upsertLocked(item); err != nil {
			return nil, err
		}
	}
	defaults := modelprofile.NormalizeConfiguration(doc.ModelProfiles)
	if profile, ok := modelprofile.Lookup(defaults, defaults.DefaultProfileID); ok && profile.Backend.Provider != nil {
		if cfg, ok := lookup.configs[strings.ToLower(profile.Backend.Provider.ModelConfigID)]; ok {
			lookup.defaultID = cfg.ID
			lookup.defaultEffort = firstNonEmpty(defaults.DefaultEffort, cfg.ReasoningEffort, cfg.DefaultReasoningEffort, "none")
			lookup.defaultFastMode = defaults.DefaultFastMode
			if cfg.ContextWindowTokens > 0 {
				lookup.contextWindow = cfg.ContextWindowTokens
			}
		}
	}
	return lookup, nil
}

func (l *modelLookup) DefaultAlias() string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	cfg, ok := l.configs[strings.ToLower(strings.TrimSpace(l.defaultID))]
	if !ok {
		return ""
	}
	return cfg.Alias
}

func (l *modelLookup) DefaultID() string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.defaultID
}

func (l *modelLookup) DefaultEffort() string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.defaultEffort
}

func (l *modelLookup) DefaultFastMode() bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.defaultFastMode
}

func (l *modelLookup) ListModelChoices() []ModelChoice {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	choices := make([]ModelChoice, 0, len(l.configs))
	if l.defaultID != "" {
		if cfg, ok := l.configs[strings.ToLower(l.defaultID)]; ok {
			choices = append(choices, l.modelChoiceLocked(cfg))
		}
	}
	for _, cfg := range l.orderedConfigsLocked() {
		if !modelconfig.IsJudgment(cfg) && !strings.EqualFold(cfg.ID, l.defaultID) {
			choices = append(choices, l.modelChoiceLocked(cfg))
		}
	}
	return choices
}

func (l *modelLookup) modelChoiceLocked(cfg ModelConfig) ModelChoice {
	cfg = l.hydrateModelConfigLocked(cfg)
	return ModelChoice{
		ID:                 cfg.ID,
		Alias:              cfg.Alias,
		Provider:           cfg.Provider,
		Model:              cfg.Model,
		ProviderEndpointID: cfg.ProviderEndpointID,
		EndpointID:         cfg.EndpointID,
		BaseURL:            cfg.BaseURL,
		Detail:             modelconfig.ChoiceDetail(cfg),
	}
}

func (l *modelLookup) ResolveModel(ctx context.Context, alias string, contextWindow int) (kernelimpl.ModelResolution, error) {
	if l == nil {
		return kernelimpl.ModelResolution{}, fmt.Errorf("gatewayapp: model lookup is nil")
	}
	l.mu.RLock()
	ref := firstNonEmpty(strings.TrimSpace(alias), l.defaultID)
	if ref == "" || len(l.configs) == 0 {
		l.mu.RUnlock()
		return kernelimpl.ModelResolution{}, fmt.Errorf("gatewayapp: no model configured; use /connect")
	}
	cfg, ok, resolveErr := l.resolveConfigLocked(ref)
	fallbackContextWindow := l.contextWindow
	defaultID := l.defaultID
	defaultEffort := l.defaultEffort
	defaultFastMode := l.defaultFastMode
	catalogStore := l.catalogStore
	l.mu.RUnlock()
	if resolveErr != nil {
		return kernelimpl.ModelResolution{}, resolveErr
	}
	if !ok && retiredDirectSelection(alias) {
		return kernelimpl.ModelResolution{}, fmt.Errorf("gatewayapp: retired model %q; use /connect chatgpt and select a model with /model", alias)
	}
	if !ok {
		return kernelimpl.ModelResolution{}, fmt.Errorf("gatewayapp: unknown model alias %q", alias)
	}
	if strings.EqualFold(cfg.ID, defaultID) && defaultEffort != "" {
		cfg.ReasoningEffort = defaultEffort
	}
	resolution, err := resolveModelFromConfig(ctx, cfg, fallbackContextWindow, contextWindow, catalogStore, l.resolveHTTPClient, l.resolveTransportHTTPClient, l.resolveAPIKey)
	if err != nil {
		return kernelimpl.ModelResolution{}, err
	}
	resolution.FastMode = strings.EqualFold(cfg.ID, defaultID) && defaultFastMode
	return resolution, nil
}

func (l *modelLookup) ResolveModelConfig(ctx context.Context, cfg ModelConfig, contextWindow int) (kernelimpl.ModelResolution, error) {
	if l == nil {
		return kernelimpl.ModelResolution{}, fmt.Errorf("gatewayapp: model lookup is nil")
	}
	l.mu.RLock()
	fallbackContextWindow := l.contextWindow
	catalogStore := l.catalogStore
	l.mu.RUnlock()
	return resolveModelFromConfig(ctx, cfg, fallbackContextWindow, contextWindow, catalogStore, l.resolveHTTPClient, l.resolveTransportHTTPClient, l.resolveAPIKey)
}

func resolveModelFromConfig(
	ctx context.Context,
	cfg ModelConfig,
	fallbackContextWindow int,
	contextWindow int,
	catalogStore *modelcatalog.Store,
	resolveHTTPClient func(context.Context, ModelConfig) (*http.Client, error),
	resolveTransportHTTPClient func(context.Context, ModelConfig) (*http.Client, error),
	resolveAPIKey func(context.Context, string) (string, error),
) (kernelimpl.ModelResolution, error) {
	cfg, err := resolveProviderCredentials(ctx, cfg, resolveHTTPClient, resolveTransportHTTPClient, resolveAPIKey)
	if err != nil {
		return kernelimpl.ModelResolution{}, err
	}
	resolved, err := modelconfig.BuildModel(cfg, modelconfig.ModelBuildOptions{
		Catalog:               catalogStore,
		ClientVersion:         version.String(),
		FallbackContextWindow: fallbackContextWindow,
		OverrideContextWindow: contextWindow,
	})
	if err != nil {
		return kernelimpl.ModelResolution{}, err
	}
	return kernelimpl.ModelResolution{
		MinimumReasoningEffort: resolved.MinimumReasoningEffort,
		Model:                  resolved.Model,
		ProfileID:              modelprofile.BuildProviderID(cfg.ID),
		ReasoningEffort:        resolved.ReasoningEffort,
		DefaultReasoningEffort: resolved.DefaultReasoningEffort,
	}, nil
}

// UseDefaultForMissingAlias preserves ordinary stale selection recovery while
// requiring an explicit new choice for a retired subscription.
func (l *modelLookup) UseDefaultForMissingAlias(alias string) bool {
	return !retiredDirectSelection(alias) && !l.HasAlias(alias)
}

func (l *modelLookup) HasAlias(alias string) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	_, ok, err := l.resolveConfigLocked(alias)
	return ok || errors.Is(err, modelconfig.ErrAmbiguousSelector)
}

func (l *modelLookup) upsert(cfg ModelConfig) (string, error) {
	if l == nil {
		return "", fmt.Errorf("gatewayapp: model lookup is nil")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.upsertLocked(cfg)
}

func (l *modelLookup) upsertLocked(cfg ModelConfig) (string, error) {
	rawConfig := cfg
	if l.configs == nil {
		l.configs = map[string]ModelConfig{}
	}
	if l.providerEndpoints == nil {
		l.providerEndpoints = map[string]ProviderEndpointConfig{}
	}
	endpointKey := strings.ToLower(strings.TrimSpace(rawConfig.ProviderEndpointID))
	if endpointKey == "" {
		provider := strings.ToLower(strings.TrimSpace(rawConfig.Provider))
		endpointID := modelconfig.NormalizeEndpointID(provider, rawConfig.EndpointID, rawConfig.BaseURL, rawConfig.API)
		endpointKey = strings.ToLower(strings.TrimSpace(modelconfig.BuildProviderEndpointID(provider, endpointID, rawConfig.BaseURL)))
	}
	endpoint, ok := l.providerEndpoints[endpointKey]
	if ok {
		endpoint = modelconfig.ApplyConfigProviderEndpointFields(endpoint, rawConfig)
		cfg = modelconfig.MergeConfigProviderEndpointWithCatalog(l.catalogStore, rawConfig, endpoint)
	} else {
		cfg = modelconfig.NormalizeConfigWithCatalog(l.catalogStore, rawConfig)
		if cfg.Provider == "" || cfg.Model == "" {
			return "", fmt.Errorf("gatewayapp: provider and model are required")
		}
		endpoint = modelconfig.ProviderEndpointFromConfig(cfg)
		cfg.ProviderEndpointID = endpoint.ID
		cfg = modelconfig.MergeConfigProviderEndpointWithCatalog(l.catalogStore, cfg, endpoint)
	}
	if cfg.Provider == "" || cfg.Model == "" {
		return "", fmt.Errorf("gatewayapp: provider and model are required")
	}
	l.providerEndpoints[strings.ToLower(endpoint.ID)] = endpoint
	for id, existing := range l.configs {
		if strings.EqualFold(strings.TrimSpace(existing.ProviderEndpointID), endpoint.ID) {
			l.configs[id] = modelconfig.MergeConfigProviderEndpointWithCatalog(l.catalogStore, existing, endpoint)
		}
	}
	l.configs[strings.ToLower(cfg.ID)] = cfg
	if cfg.ContextWindowTokens > 0 && !modelconfig.IsJudgment(cfg) {
		l.contextWindow = cfg.ContextWindowTokens
	}
	return cfg.ID, nil
}

// beginPinnedUpsert keeps one candidate Runtime model invisible until the
// caller proves the matching durable Session mutation committed. It returns
// every model rehydrated through the candidate's shared provider endpoint so
// placement can stage the same execution configuration. Reads block while the
// Session revision CAS is in flight; rollback restores the complete lookup
// state changed by endpoint hydration and context-window selection.
func (l *modelLookup) beginPinnedUpsert(cfg ModelConfig) ([]ModelConfig, func(bool), error) {
	if l == nil {
		return nil, nil, fmt.Errorf("gatewayapp: model lookup is nil")
	}
	l.mu.Lock()
	before := l.cloneCatalog()
	configuredID, err := l.upsertLocked(cfg)
	if err != nil {
		l.mu.Unlock()
		return nil, nil, err
	}
	configured := l.configs[strings.ToLower(strings.TrimSpace(configuredID))]
	affected := make([]ModelConfig, 0, len(l.configs))
	for _, current := range l.orderedConfigsLocked() {
		if strings.EqualFold(strings.TrimSpace(current.ProviderEndpointID), configured.ProviderEndpointID) {
			affected = append(affected, current)
		}
	}
	var once sync.Once
	return affected, func(committed bool) {
		once.Do(func() {
			if !committed {
				l.modelCatalog = before
			}
			l.mu.Unlock()
		})
	}, nil
}

func (l *modelLookup) Delete(alias string) error {
	if l == nil {
		return fmt.Errorf("gatewayapp: model lookup is nil")
	}
	key := strings.ToLower(strings.TrimSpace(alias))
	if key == "" {
		return fmt.Errorf("gatewayapp: model alias is required")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg, ok, resolveErr := l.resolveConfigLocked(alias)
	if resolveErr != nil {
		return resolveErr
	}
	if !ok {
		return fmt.Errorf("gatewayapp: unknown model alias %q", alias)
	}
	delete(l.configs, strings.ToLower(cfg.ID))
	if !l.providerEndpointReferencedLocked(cfg.ProviderEndpointID) {
		delete(l.providerEndpoints, strings.ToLower(strings.TrimSpace(cfg.ProviderEndpointID)))
	}
	// deleteModelSelection chooses a replacement in ModelProfiles. Only the
	// provider records of this isolated candidate will be saved.
	return nil
}

func (c modelCatalog) cloneCatalog() modelCatalog {
	c.providerEndpoints = maps.Clone(c.providerEndpoints)
	c.configs = maps.Clone(c.configs)
	for id, cfg := range c.configs {
		c.configs[id] = cloneSessionModelConfig(cfg)
	}
	return c
}

func (l *modelLookup) snapshot() modelCatalog {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.cloneCatalog()
}

func (l *modelLookup) replaceCatalog(catalog modelCatalog) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.modelCatalog = catalog
}

func (l *modelLookup) orderedConfigsLocked() []ModelConfig {
	configs := make([]ModelConfig, 0, len(l.configs))
	for _, cfg := range l.configs {
		configs = append(configs, cloneSessionModelConfig(cfg))
	}
	sort.Slice(configs, func(i, j int) bool {
		return strings.ToLower(strings.TrimSpace(configs[i].Alias+" "+configs[i].ID)) < strings.ToLower(strings.TrimSpace(configs[j].Alias+" "+configs[j].ID))
	})
	return configs
}

// providerConfig exports only endpoint and model records. The legacy
// models.default_* keys are input to configstore migration, never a selection.
func (l *modelLookup) providerConfig() persistedModelConfig {
	l.mu.RLock()
	defer l.mu.RUnlock()
	endpoints := slices.Collect(maps.Values(l.providerEndpoints))
	sort.Slice(endpoints, func(i, j int) bool {
		return strings.ToLower(endpoints[i].ID) < strings.ToLower(endpoints[j].ID)
	})
	return persistedModelConfig{ProviderEndpoints: endpoints, Configs: l.orderedConfigsLocked()}
}

func (l *modelLookup) presentationModels() ([]ModelConfig, string) {
	if l == nil {
		return nil, ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.orderedConfigsLocked(), l.defaultID
}

func (l *modelLookup) Config(alias string) (ModelConfig, bool) {
	cfg, ok, err := l.ResolveConfigIfPresent(alias)
	return cfg, ok && err == nil
}

func (l *modelLookup) ResolveConfig(alias string) (ModelConfig, error) {
	if l == nil {
		return ModelConfig{}, fmt.Errorf("gatewayapp: model lookup is nil")
	}
	key := strings.ToLower(strings.TrimSpace(alias))
	if key == "" {
		return ModelConfig{}, fmt.Errorf("gatewayapp: model alias is required")
	}
	cfg, ok, err := l.ResolveConfigIfPresent(key)
	if err != nil {
		return ModelConfig{}, err
	}
	if !ok {
		return ModelConfig{}, fmt.Errorf("gatewayapp: unknown model alias %q", alias)
	}
	return cfg, nil
}

// ResolveConfigIfPresent resolves one configured ID or unambiguous selector and
// distinguishes an absent selection from an invalid ambiguous selection.
func (l *modelLookup) ResolveConfigIfPresent(alias string) (ModelConfig, bool, error) {
	if l == nil {
		return ModelConfig{}, false, fmt.Errorf("gatewayapp: model lookup is nil")
	}
	key := strings.ToLower(strings.TrimSpace(alias))
	if key == "" {
		return ModelConfig{}, false, nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.resolveConfigLocked(key)
}

func (l *modelLookup) resolveConfigLocked(ref string) (ModelConfig, bool, error) {
	configs := make([]ModelConfig, 0, len(l.configs))
	for _, cfg := range l.configs {
		configs = append(configs, l.hydrateModelConfigLocked(cfg))
	}
	return modelconfig.ResolveSelector(configs, ref)
}

func (l *modelLookup) providerEndpointReferencedLocked(profileID string) bool {
	profileID = strings.ToLower(strings.TrimSpace(profileID))
	if profileID == "" {
		return false
	}
	for _, cfg := range l.configs {
		if strings.EqualFold(strings.TrimSpace(cfg.ProviderEndpointID), profileID) {
			return true
		}
	}
	return false
}

func (l *modelLookup) hydrateModelConfigLocked(cfg ModelConfig) ModelConfig {
	var catalog *modelcatalog.Store
	if l != nil {
		catalog = l.catalogStore
	}
	if l != nil && strings.TrimSpace(cfg.ProviderEndpointID) != "" {
		if endpoint, ok := l.providerEndpoints[strings.ToLower(strings.TrimSpace(cfg.ProviderEndpointID))]; ok {
			merged := modelconfig.ApplyProviderEndpoint(cfg, endpoint)
			merged = modelconfig.RestoreSavedCapabilitiesWithCatalog(catalog, merged)
			return modelconfig.MergeConfigProviderEndpointWithCatalog(catalog, merged, endpoint)
		}
	}
	if strings.TrimSpace(cfg.Provider) != "" && strings.TrimSpace(cfg.Model) != "" &&
		(strings.TrimSpace(cfg.BaseURL) != "" || strings.TrimSpace(cfg.ProviderEndpointID) == "") {
		cfg = modelconfig.RestoreSavedCapabilitiesWithCatalog(catalog, cfg)
	}
	return modelconfig.NormalizeConfigWithCatalog(catalog, cfg)
}

// resolveProviderCredentials hydrates one activation-owned provider configuration
// for either conversational generation or typed evaluation.
func resolveProviderCredentials(ctx context.Context, cfg ModelConfig,
	resolveHTTPClient func(context.Context, ModelConfig) (*http.Client, error),
	resolveTransportHTTPClient func(context.Context, ModelConfig) (*http.Client, error),
	resolveAPIKey func(context.Context, string) (string, error),
) (ModelConfig, error) {
	if strings.TrimSpace(cfg.CredentialRef) != "" {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.CredentialRef)), "apikey:") {
			if resolveAPIKey == nil {
				return ModelConfig{}, fmt.Errorf("gatewayapp: managed model credential %q is unavailable", cfg.CredentialRef)
			}
			token, err := resolveAPIKey(ctx, cfg.CredentialRef)
			if err != nil {
				if errors.Is(err, credentialstore.ErrInvalidCredential) {
					return ModelConfig{}, errors.New("model credential is invalid; reconnect with /connect")
				}
				return ModelConfig{}, fmt.Errorf("gatewayapp: resolve model credential %q: %w", cfg.CredentialRef, err)
			}
			cfg.Token = token
			cfg.PersistToken = false
		} else {
			if resolveHTTPClient == nil {
				return ModelConfig{}, fmt.Errorf("gatewayapp: managed model credential %q is unavailable", cfg.CredentialRef)
			}
			client, err := resolveHTTPClient(ctx, cfg)
			if err != nil {
				return ModelConfig{}, err
			}
			cfg.HTTPClient = client
		}
	}
	if cfg.HTTPClient == nil && resolveTransportHTTPClient != nil {
		client, err := resolveTransportHTTPClient(ctx, cfg)
		if err != nil {
			return ModelConfig{}, fmt.Errorf("gatewayapp: resolve provider HTTP client: %w", err)
		}
		cfg.HTTPClient = client
	}
	return cfg, nil
}
