// Package modelconfig owns Caelis provider endpoints, configured model records,
// onboarding templates, and construction of SDK model implementations.
package modelconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

// Config is the complete Control-owned configuration for one selectable model.
type Config struct {
	ID       string `json:"id,omitempty"`
	Alias    string `json:"alias,omitempty"`
	Provider string `json:"provider,omitempty"`
	// ProviderEndpointID references the provider endpoint infrastructure used
	// by this configured model. It is not a product ModelProfile ID.
	ProviderEndpointID string        `json:"provider_endpoint_id,omitempty"`
	EndpointID         string        `json:"endpoint_id,omitempty"`
	API                model.APIType `json:"api,omitempty"`
	Model              string        `json:"model,omitempty"`
	BaseURL            string        `json:"base_url,omitempty"`
	HTTPClient         *http.Client  `json:"-"`
	Token              string        `json:"token,omitempty"`
	// CredentialRef identifies a Control-owned credential without persisting
	// the credential material in the model profile.
	CredentialRef string `json:"credential_ref,omitempty"`

	PersistToken        bool           `json:"persist_token,omitempty"`
	AuthType            model.AuthType `json:"auth_type,omitempty"`
	HeaderKey           string         `json:"header_key,omitempty"`
	ContextWindowTokens int            `json:"context_window_tokens,omitempty"`
	// RecommendedWindowTokens is the channel's already adjusted recommendation
	// when it differs from the full context. Older records store only the
	// accepted ContextWindowTokens and must not be discounted again.
	RecommendedWindowTokens int `json:"recommended_window_tokens,omitempty"`
	// WorkingWindowTokens overrides the recommendation within the connection limit.
	WorkingWindowTokens    int      `json:"working_window_tokens,omitempty"`
	MaxInputTokens         int      `json:"max_input_tokens,omitempty"`
	ReasoningEffort        string   `json:"reasoning_effort,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	ReasoningLevels        []string `json:"reasoning_levels,omitzero"`
	ReasoningMode          string   `json:"reasoning_mode,omitempty"`
	// ImageInput pins the accepted model's image capability. Nil is reserved for
	// unknown capabilities and is distinct from explicit false.
	ImageInput *bool `json:"image_input,omitempty"`
	// CapabilitiesPinned freezes the accepted snapshot for runtime use.
	CapabilitiesPinned bool `json:"capabilities_pinned,omitempty"`
	// CatalogFallback identifies only inferred fields eligible for a one-time
	// exact match when the Host reopens the saved configuration.
	CatalogFallback CatalogFallback `json:"catalog_fallback,omitzero"`
	// AudioInput pins the accepted model's audio capability. Nil is reserved for
	// incomplete or older configurations and is distinct from explicit false.
	AudioInput *bool `json:"audio_input,omitempty"`
	// SpeedModes is the accepted endpoint's request-speed capability snapshot.
	SpeedModes []modelcatalog.SpeedMode `json:"speed_modes,omitzero"`
	// MaxOutputTok is the default per-request output token budget.
	MaxOutputTok int `json:"max_output_tokens,omitempty"`
	// MaxOutputLimit records the model's hard output token ceiling when distinct
	// from MaxOutputTok.
	MaxOutputLimit          int           `json:"max_output_limit,omitempty"`
	Timeout                 time.Duration `json:"timeout,omitempty"`
	StreamFirstEventTimeout time.Duration `json:"stream_first_event_timeout,omitempty"`
}

// ProviderEndpointConfig stores endpoint and credential data shared by
// configured provider models. It is infrastructure configuration, not a
// product-selectable modelprofile.ModelProfile.
type ProviderEndpointConfig struct {
	ID                      string         `json:"id,omitempty"`
	Provider                string         `json:"provider,omitempty"`
	EndpointID              string         `json:"endpoint_id,omitempty"`
	API                     model.APIType  `json:"api,omitempty"`
	BaseURL                 string         `json:"base_url,omitempty"`
	HTTPClient              *http.Client   `json:"-"`
	Token                   string         `json:"token,omitempty"`
	CredentialRef           string         `json:"credential_ref,omitempty"`
	PersistToken            bool           `json:"persist_token,omitempty"`
	AuthType                model.AuthType `json:"auth_type,omitempty"`
	HeaderKey               string         `json:"header_key,omitempty"`
	Timeout                 time.Duration  `json:"timeout,omitempty"`
	StreamFirstEventTimeout time.Duration  `json:"stream_first_event_timeout,omitempty"`
}

// Choice is the presentation-neutral identity of one configured model.
type Choice struct {
	// Judgment choices remain visible for connection management, not /model.
	Judgment           bool
	ID                 string
	Alias              string
	DisplayName        string
	ProfileID          string
	Backend            string
	Provider           string
	Model              string
	ProviderEndpointID string
	EndpointID         string
	BaseURL            string
	Detail             string
	ReasoningLevels    []string
	// ReasoningEffort is the configured default, or the effective effort when
	// Current is true. FastMode is meaningful only for that current selection.
	ReasoningEffort     string
	FastSupported       bool
	FastMode            bool
	Current             bool
	ContextWindowTokens int
}

// SpeedModesForConfig returns the saved or native non-default request-speed levels
// when the configured model uses an official OpenAI endpoint whose wire
// protocol supports service tier requests.
func SpeedModesForConfig(cfg Config) []modelcatalog.SpeedMode {
	return SpeedModesForConfigWithCatalog(nil, cfg)
}

// SpeedModesForConfigWithCatalog returns non-default request-speed levels using
// an optional offline catalog store strictly without network I/O.
func SpeedModesForConfigWithCatalog(catalog *modelcatalog.Store, cfg Config) []modelcatalog.SpeedMode {
	cfg = NormalizeConfigWithCatalog(catalog, cfg)
	if !isOfficialOpenAIOrChatGPTEndpoint(cfg.Provider, cfg.API, cfg.BaseURL) {
		return nil
	}
	if cfg.SpeedModes != nil || cfg.CapabilitiesPinned {
		return slices.Clone(cfg.SpeedModes)
	}
	if caps, ok := lookupCatalogCapabilities(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model); ok && len(caps.SpeedModes) > 0 {
		return append([]modelcatalog.SpeedMode(nil), caps.SpeedModes...)
	}
	return RestoreSavedCapabilitiesWithCatalog(catalog, cfg).SpeedModes
}

// SupportsSpeedMode reports whether level is present in the configured model's
// maintained non-default speed-mode list.
func SupportsSpeedMode(cfg Config, level string) bool {
	return SupportsSpeedModeWithCatalog(nil, cfg, level)
}

// SupportsSpeedModeWithCatalog reports speed-mode support using an optional
// offline catalog store strictly without network I/O.
func SupportsSpeedModeWithCatalog(catalog *modelcatalog.Store, cfg Config, level string) bool {
	level = strings.ToLower(strings.TrimSpace(level))
	for _, mode := range SpeedModesForConfigWithCatalog(catalog, cfg) {
		if mode.Level == level {
			return true
		}
	}
	return false
}

// NormalizeConfig canonicalizes identifiers, endpoint defaults, credentials,
// and model limits.
func NormalizeConfig(cfg Config) Config {
	return NormalizeConfigWithCatalog(nil, cfg)
}

// NormalizeConfigWithCatalog canonicalizes identifiers, endpoint defaults,
// credentials, and model limits using an optional offline catalog store without
// network I/O. When a config explicitly references a ProviderEndpointID whose
// BaseURL has not been merged yet, capability restoration is deferred until the
// actual endpoint is merged so an empty BaseURL is never mistaken for an
// official direct vendor endpoint.
func NormalizeConfigWithCatalog(catalog *modelcatalog.Store, cfg Config) Config {
	return normalizeConfigWithCatalog(catalog, cfg, false)
}

func normalizeConfigWithCatalog(catalog *modelcatalog.Store, cfg Config, endpointResolved bool) Config {
	rawBaseURL := strings.TrimSpace(cfg.BaseURL)
	rawProviderEndpointID := strings.ToLower(strings.TrimSpace(cfg.ProviderEndpointID))
	rawProvider := strings.ToLower(strings.TrimSpace(cfg.Provider))

	cfg.SpeedModes = slices.Clone(cfg.SpeedModes)
	if cfg.ImageInput != nil {
		value := *cfg.ImageInput
		cfg.ImageInput = &value
	}
	if cfg.AudioInput != nil {
		value := *cfg.AudioInput
		cfg.AudioInput = &value
	}
	cfg.ID = strings.ToLower(strings.TrimSpace(cfg.ID))
	cfg.Provider = rawProvider
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.CredentialRef = strings.ToLower(strings.TrimSpace(cfg.CredentialRef))
	cfg.EndpointID = NormalizeEndpointID(cfg.Provider, cfg.EndpointID, cfg.BaseURL, cfg.API)
	cfg.ProviderEndpointID = rawProviderEndpointID
	if cfg.ProviderEndpointID == "" {
		cfg.ProviderEndpointID = BuildProviderEndpointID(cfg.Provider, cfg.EndpointID, cfg.BaseURL)
	}
	cfg.Alias = strings.ToLower(strings.TrimSpace(cfg.Alias))
	if cfg.Alias == "" {
		cfg.Alias = BuildAlias(cfg.Provider, cfg.Model)
	}
	if id := BuildModelID(cfg.ProviderEndpointID, cfg.Alias); id != "" {
		cfg.ID = id
	}
	if cfg.API == "" {
		cfg.API = defaultAPIForEndpoint(cfg.Provider, cfg.BaseURL)
	}
	if cfg.AuthType == "" {
		cfg.AuthType = DefaultAuthTypeForEndpoint(cfg.Provider, cfg.BaseURL)
	}
	if cfg.DefaultReasoningEffort == "" && cfg.ReasoningEffort != "" {
		cfg.DefaultReasoningEffort = cfg.ReasoningEffort
	}
	unresolvedExternalEndpoint := !endpointResolved && rawBaseURL == "" && rawProviderEndpointID != ""
	if !unresolvedExternalEndpoint && cfg.Provider != "" && cfg.Model != "" {
		needsRestore := cfg.ReasoningMode == "" ||
			(cfg.ReasoningMode != modelcatalog.ReasoningModeNone && (cfg.ReasoningLevels == nil || cfg.DefaultReasoningEffort == "")) ||
			cfg.ImageInput == nil ||
			cfg.AudioInput == nil ||
			cfg.SpeedModes == nil ||
			(catalog != nil && cfg.MaxOutputTok <= 0) ||
			cfg.MaxOutputLimit <= 0
		if needsRestore {
			restoreMaxOut := cfg.ReasoningMode == "" || catalog != nil
			restored := RestoreSavedCapabilitiesWithCatalog(catalog, cfg)
			cfg.ImageInput, cfg.AudioInput, cfg.SpeedModes = restored.ImageInput, restored.AudioInput, restored.SpeedModes
			cfg.ReasoningLevels, cfg.DefaultReasoningEffort = restored.ReasoningLevels, restored.DefaultReasoningEffort
			cfg.ReasoningMode = restored.ReasoningMode
			if restoreMaxOut && cfg.MaxOutputTok <= 0 && restored.MaxOutputTok > 0 {
				cfg.MaxOutputTok = restored.MaxOutputTok
			}
			if cfg.MaxOutputLimit <= 0 && restored.MaxOutputLimit > 0 {
				cfg.MaxOutputLimit = restored.MaxOutputLimit
			}
			if cfg.ReasoningMode == "" {
				if caps, ok := lookupCatalogCapabilities(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model); ok {
					cfg.ReasoningMode = caps.ReasoningMode
				}
			}
		}
	}
	if cfg.MaxOutputTok <= 0 {
		cfg.MaxOutputTok = 4096
	}
	if cfg.MaxOutputLimit < 0 {
		cfg.MaxOutputLimit = 0
	}
	if cfg.ContextWindowTokens < 0 {
		cfg.ContextWindowTokens = 0
	}
	if cfg.MaxInputTokens < 0 {
		cfg.MaxInputTokens = 0
	}
	if cfg.ContextWindowTokens > 0 && cfg.MaxInputTokens > cfg.ContextWindowTokens {
		cfg.MaxInputTokens = cfg.ContextWindowTokens
	}
	if len(cfg.ReasoningLevels) > 0 {
		cfg.ReasoningLevels = DedupeNonEmptyStrings(cfg.ReasoningLevels)
	}
	return cfg
}

// NormalizeProviderEndpoint canonicalizes one shared provider endpoint.
func NormalizeProviderEndpoint(endpoint ProviderEndpointConfig) ProviderEndpointConfig {
	endpoint.ID = strings.ToLower(strings.TrimSpace(endpoint.ID))
	endpoint.Provider = strings.ToLower(strings.TrimSpace(endpoint.Provider))
	endpoint.CredentialRef = strings.ToLower(strings.TrimSpace(endpoint.CredentialRef))
	endpoint.EndpointID = NormalizeEndpointID(endpoint.Provider, endpoint.EndpointID, endpoint.BaseURL, endpoint.API)
	if endpoint.ID == "" {
		endpoint.ID = BuildProviderEndpointID(endpoint.Provider, endpoint.EndpointID, endpoint.BaseURL)
	}
	if endpoint.API == "" {
		endpoint.API = defaultAPIForEndpoint(endpoint.Provider, endpoint.BaseURL)
	}
	if endpoint.AuthType == "" {
		endpoint.AuthType = DefaultAuthTypeForEndpoint(endpoint.Provider, endpoint.BaseURL)
	}
	return endpoint
}

// ProviderEndpointFromConfig extracts shared endpoint and authentication fields.
func ProviderEndpointFromConfig(cfg Config) ProviderEndpointConfig {
	cfg = NormalizeConfig(cfg)
	return NormalizeProviderEndpoint(ProviderEndpointConfig{
		ID:                      cfg.ProviderEndpointID,
		Provider:                cfg.Provider,
		EndpointID:              cfg.EndpointID,
		API:                     cfg.API,
		BaseURL:                 cfg.BaseURL,
		HTTPClient:              cfg.HTTPClient,
		Token:                   cfg.Token,
		CredentialRef:           cfg.CredentialRef,
		PersistToken:            cfg.PersistToken,
		AuthType:                cfg.AuthType,
		HeaderKey:               cfg.HeaderKey,
		Timeout:                 cfg.Timeout,
		StreamFirstEventTimeout: cfg.StreamFirstEventTimeout,
	})
}

// ApplyConfigProviderEndpointFields overlays endpoint-owned values that are
// explicitly present in cfg onto one existing shared provider endpoint.
// Omitted values retain the current endpoint truth, so adding a model cannot
// accidentally clear credentials or connection settings.
func ApplyConfigProviderEndpointFields(current ProviderEndpointConfig, cfg Config) ProviderEndpointConfig {
	raw := cfg
	candidate := ProviderEndpointFromConfig(cfg)
	current = NormalizeProviderEndpoint(current)
	if current.ID == "" {
		current.ID = candidate.ID
	}
	if strings.TrimSpace(raw.Provider) != "" {
		current.Provider = candidate.Provider
	}
	if strings.TrimSpace(raw.EndpointID) != "" {
		current.EndpointID = candidate.EndpointID
	}
	if raw.API != "" {
		current.API = candidate.API
	}
	if strings.TrimSpace(raw.BaseURL) != "" {
		current.BaseURL = candidate.BaseURL
	}
	if raw.HTTPClient != nil {
		current.HTTPClient = raw.HTTPClient
	}
	if strings.TrimSpace(raw.Token) != "" {
		current.Token = candidate.Token
	}
	if strings.TrimSpace(raw.CredentialRef) != "" {
		current.CredentialRef = candidate.CredentialRef
		current.Token = ""
		current.PersistToken = false
	}
	if raw.PersistToken {
		current.PersistToken = true
	}
	if raw.AuthType != "" {
		current.AuthType = candidate.AuthType
	}
	if strings.TrimSpace(raw.HeaderKey) != "" {
		current.HeaderKey = candidate.HeaderKey
	}
	if raw.Timeout > 0 {
		current.Timeout = raw.Timeout
	}
	if raw.StreamFirstEventTimeout > 0 {
		current.StreamFirstEventTimeout = raw.StreamFirstEventTimeout
	}
	return NormalizeProviderEndpoint(current)
}

// ConfigCarriesProviderEndpointFields reports whether cfg contains any
// provider-endpoint-owned data.
func ConfigCarriesProviderEndpointFields(cfg Config) bool {
	return strings.TrimSpace(cfg.Provider) != "" ||
		strings.TrimSpace(cfg.EndpointID) != "" ||
		strings.TrimSpace(cfg.BaseURL) != "" ||
		strings.TrimSpace(cfg.Token) != "" ||
		strings.TrimSpace(cfg.CredentialRef) != "" ||
		strings.TrimSpace(cfg.HeaderKey) != "" ||
		cfg.HTTPClient != nil ||
		cfg.API != "" ||
		cfg.AuthType != "" ||
		cfg.Timeout > 0 ||
		cfg.StreamFirstEventTimeout > 0
}

// ApplyProviderEndpoint overlays endpoint-owned connection fields onto cfg
// without prematurely restoring capabilities or defaults. Callers can then
// restore omitted capabilities once against the merged endpoint and catalog.
func ApplyProviderEndpoint(cfg Config, endpoint ProviderEndpointConfig) Config {
	endpoint = NormalizeProviderEndpoint(endpoint)
	cfg.SpeedModes = slices.Clone(cfg.SpeedModes)
	if cfg.ImageInput != nil {
		value := *cfg.ImageInput
		cfg.ImageInput = &value
	}
	if cfg.AudioInput != nil {
		value := *cfg.AudioInput
		cfg.AudioInput = &value
	}
	cfg.ProviderEndpointID = endpoint.ID
	cfg.Provider = firstNonEmpty(endpoint.Provider, cfg.Provider)
	cfg.EndpointID = endpoint.EndpointID
	cfg.API = FirstNonEmptyAPI(endpoint.API, cfg.API)
	cfg.BaseURL = firstNonEmpty(endpoint.BaseURL, cfg.BaseURL)
	cfg.HTTPClient = FirstNonNilHTTPClient(endpoint.HTTPClient, cfg.HTTPClient)
	cfg.Token = firstNonEmpty(endpoint.Token, cfg.Token)
	cfg.CredentialRef = firstNonEmpty(endpoint.CredentialRef, cfg.CredentialRef)
	cfg.PersistToken = endpoint.PersistToken || cfg.PersistToken
	cfg.AuthType = FirstNonEmptyAuthType(endpoint.AuthType, cfg.AuthType)
	cfg.HeaderKey = firstNonEmpty(endpoint.HeaderKey, cfg.HeaderKey)
	if endpoint.Timeout > 0 {
		cfg.Timeout = endpoint.Timeout
	}
	if endpoint.StreamFirstEventTimeout > 0 {
		cfg.StreamFirstEventTimeout = endpoint.StreamFirstEventTimeout
	}
	return cfg
}

// MergeConfigProviderEndpoint hydrates a model record from its provider endpoint.
func MergeConfigProviderEndpoint(cfg Config, endpoint ProviderEndpointConfig) Config {
	return MergeConfigProviderEndpointWithCatalog(nil, cfg, endpoint)
}

// MergeConfigProviderEndpointWithCatalog merges endpoint-owned fields before
// normalizing and restoring omitted capabilities using an optional offline
// catalog store, ensuring endpoint BaseURL/API truth governs channel checks.
func MergeConfigProviderEndpointWithCatalog(catalog *modelcatalog.Store, cfg Config, endpoint ProviderEndpointConfig) Config {
	return normalizeConfigWithCatalog(catalog, ApplyProviderEndpoint(cfg, endpoint), true)
}

// SupportsReasoningEffort reports whether cfg accepts an effort value.
func SupportsReasoningEffort(cfg Config, effort string) bool {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" || effort == "none" {
		return true
	}
	for _, level := range cfg.ReasoningLevels {
		if strings.EqualFold(strings.TrimSpace(level), effort) {
			return true
		}
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.ReasoningMode))
	switch mode {
	case "toggle":
		return effort == "none" || effort == "high" || effort == "max" || effort == "enabled"
	case "fixed":
		return effort == "low" || effort == "medium" || effort == "high"
	case "":
		return true
	default:
		return false
	}
}

// DefaultAPIForProvider returns the maintained protocol dialect for a provider.
func DefaultAPIForProvider(provider string) model.APIType {
	if template, ok := LookupProvider(provider); ok {
		return template.API
	}
	return savedProviderDefaults[strings.ToLower(strings.TrimSpace(provider))].API
}

func defaultAPIForEndpoint(provider, baseURL string) model.APIType {
	if saved, ok := savedProviderDefaults[provider]; ok {
		if endpoint, found := EndpointForBaseURL(saved, baseURL); found && endpoint.API != "" {
			return endpoint.API
		}
	}
	return DefaultAPIForProvider(provider)
}

// SanitizePersistedConfig removes profile-owned and derivable runtime fields.
func SanitizePersistedConfig(cfg Config) Config {
	cfg = NormalizeConfig(cfg)
	if cfg.ProviderEndpointID != "" {
		cfg.Provider = ""
		cfg.EndpointID = ""
		cfg.API = ""
		cfg.BaseURL = ""
		cfg.HTTPClient = nil
		cfg.Token = ""
		cfg.CredentialRef = ""
		cfg.PersistToken = false
		cfg.AuthType = ""
		cfg.HeaderKey = ""
		cfg.Timeout = 0
		cfg.StreamFirstEventTimeout = 0
	}
	if !cfg.PersistToken {
		cfg.Token = ""
	}
	if cfg.DefaultReasoningEffort == cfg.ReasoningEffort {
		cfg.DefaultReasoningEffort = ""
	}
	cfg.PersistToken = false
	cfg.HTTPClient = nil
	cfg.Timeout = 0
	return cfg
}

// SanitizePersistedProviderEndpoint removes transient fields and credentials.
func SanitizePersistedProviderEndpoint(endpoint ProviderEndpointConfig) ProviderEndpointConfig {
	endpoint = NormalizeProviderEndpoint(endpoint)
	if endpoint.CredentialRef != "" {
		endpoint.Token = ""
		endpoint.PersistToken = false
	} else if !endpoint.PersistToken {
		endpoint.Token = ""
	}
	endpoint.PersistToken = false
	endpoint.HTTPClient = nil
	endpoint.Timeout = 0
	return endpoint
}

// DefaultAuthTypeForProvider returns the maintained authentication scheme.
func DefaultAuthTypeForProvider(provider string) model.AuthType {
	template, ok := LookupProvider(provider)
	if !ok {
		if legacy := savedProviderDefaults[strings.ToLower(strings.TrimSpace(provider))]; legacy.AuthType != "" {
			return legacy.AuthType
		}
		return model.AuthAPIKey
	}
	if template.AuthType == "" {
		return model.AuthAPIKey
	}
	return template.AuthType
}

// DefaultAuthTypeForEndpoint returns endpoint-specific authentication while
// preserving the provider default for custom or legacy endpoints.
func DefaultAuthTypeForEndpoint(provider string, baseURL string) model.AuthType {
	template, ok := LookupProvider(provider)
	if endpoint, found := EndpointForBaseURL(template, baseURL); ok && found {
		if endpoint.NoAuthRequired {
			return model.AuthNone
		}
		if endpoint.AuthType != "" {
			return endpoint.AuthType
		}
	}
	if legacy, ok := savedProviderDefaults[strings.ToLower(strings.TrimSpace(provider))]; ok {
		if endpoint, found := EndpointForBaseURL(legacy, baseURL); found && endpoint.AuthType != "" {
			return endpoint.AuthType
		}
	}
	return DefaultAuthTypeForProvider(provider)
}

// EndpointUsesNoAuth reports whether the maintained or provider-default policy
// for an endpoint uses no authentication.
func EndpointUsesNoAuth(provider string, baseURL string) bool {
	return DefaultAuthTypeForEndpoint(provider, baseURL) == model.AuthNone
}

// BuildAlias returns the provider/model alias retained for configuration and
// command compatibility. DisplayName projects the model label separately.
func BuildAlias(provider string, modelName string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	modelName = strings.TrimSpace(modelName)
	if provider == "" {
		return strings.ToLower(modelName)
	}
	if modelName == "" {
		return provider
	}
	return strings.ToLower(provider + "/" + modelName)
}

// DisplayName returns a model label independently of its endpoint-qualified
// alias and durable identity. Gateway model IDs already name their upstream.
func DisplayName(cfg Config) string {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "magpie") {
		if cfg.API == APIOpenAIDecisions && cfg.Model == magpieLuna {
			return MagpieLunaDecisions
		}
		return strings.TrimSpace(cfg.Model)
	}
	alias := firstNonEmpty(cfg.Alias, BuildAlias(cfg.Provider, cfg.Model), cfg.ID)
	if strings.EqualFold(alias, BuildAlias(cfg.Provider, cfg.Model)) {
		if strings.EqualFold(cfg.Provider, "chatgpt") {
			if key, ok := modelcatalog.ResolveCanonicalKey(cfg.Provider, string(cfg.API), cfg.Model); ok {
				return key.String()
			}
		}
		if template, ok := LookupProvider(cfg.Provider); ok {
			return BuildAlias(template.Label, cfg.Model)
		}
	}
	return alias
}

// BuildProviderEndpointID returns a stable provider-endpoint identity.
func BuildProviderEndpointID(provider string, endpointID string, baseURL string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	endpointID = sanitizeConfigIDPart(firstNonEmpty(strings.TrimSpace(endpointID), "default"))
	if endpointID == "custom" || strings.HasPrefix(endpointID, "custom-") {
		endpointID = "custom-" + shortConfigHash(normalizedConfigBaseURL(baseURL))
	}
	if provider == "" {
		return endpointID
	}
	return provider + "@" + endpointID
}

// BuildModelID qualifies a visible alias by its provider profile.
func BuildModelID(profileID string, alias string) string {
	profileID = strings.ToLower(strings.TrimSpace(profileID))
	alias = strings.ToLower(strings.TrimSpace(alias))
	if profileID == "" {
		return alias
	}
	if alias == "" {
		return profileID
	}
	return profileID + "/" + alias
}

// NormalizeEndpointID resolves maintained endpoints and hashes custom URLs.
func NormalizeEndpointID(provider string, endpointID string, baseURL string, api model.APIType) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	endpointID = sanitizeConfigIDPart(endpointID)
	// "judgment" is also the HTTP onboarding protocol selector. Its identity
	// must agree with magpie-judgment and include a non-default gateway address.
	if provider == "magpie" && (endpointID == "judgment" || endpointID == "decisions" || endpointID == "" && judgmentAPI(api)) {
		if endpointID == "" {
			endpointID = "judgment"
			if api == APIOpenAIDecisions {
				endpointID = "decisions"
			}
		}
		normalizedBaseURL := normalizedConfigBaseURL(baseURL)
		if normalizedBaseURL == "" || normalizedBaseURL == "http://127.0.0.1:3425/v1" {
			return endpointID
		}
		return endpointID + "-" + shortConfigHash(normalizedBaseURL)
	}
	if endpointID != "" {
		return endpointID
	}
	normalizedBaseURL := normalizedConfigBaseURL(baseURL)
	if provider == "custom" {
		protocol := "responses"
		switch api {
		case model.APIOpenAICompatible:
			protocol = "chat"
		case model.APIAnthropicCompatible:
			protocol = "messages"
		case APISystemOne:
			protocol = "judgment"
		case APIOpenAIDecisions:
			protocol = "decisions"
		}
		return protocol + "-" + shortConfigHash(normalizedBaseURL)
	}
	if provider == "volcengine" && api == model.APIVolcengineCoding {
		return "coding-plan"
	}
	if template, ok := LookupProvider(provider); ok {
		if endpoint, found := EndpointForBaseURL(template, baseURL); found {
			return sanitizeConfigIDPart(endpoint.ID)
		}
	}
	if legacy, ok := savedProviderDefaults[provider]; ok {
		if endpoint, found := EndpointForBaseURL(legacy, baseURL); found {
			return sanitizeConfigIDPart(endpoint.ID)
		}
	}
	if normalizedBaseURL == "" {
		return "default"
	}
	return "custom-" + shortConfigHash(normalizedBaseURL)
}

// ChoiceDetail returns a concise endpoint description for a configured model.
func ChoiceDetail(cfg Config) string {
	label := strings.TrimSpace(cfg.Provider)
	if label == "" {
		label = "direct"
	}
	if endpoint := strings.TrimSpace(cfg.EndpointID); endpoint != "" && endpoint != "default" && endpoint != "local" && endpoint != "judgment" {
		if strings.HasPrefix(endpoint, "custom-") || strings.HasPrefix(endpoint, "judgment-") || strings.HasPrefix(endpoint, "decisions-") {
			if address, err := url.Parse(cfg.BaseURL); err == nil && address.Host != "" {
				endpoint = address.Host
			}
		}
		label += " · " + endpoint
	}
	return label
}

// ChoiceFromConfig projects a configured model into selection metadata.
func ChoiceFromConfig(cfg Config) Choice {
	cfg = NormalizeConfig(cfg)
	return Choice{
		Judgment:            IsJudgment(cfg),
		ID:                  cfg.ID,
		Alias:               cfg.Alias,
		DisplayName:         DisplayName(cfg),
		Backend:             "provider",
		Provider:            cfg.Provider,
		Model:               cfg.Model,
		ProviderEndpointID:  cfg.ProviderEndpointID,
		EndpointID:          cfg.EndpointID,
		BaseURL:             cfg.BaseURL,
		Detail:              ChoiceDetail(cfg),
		ReasoningLevels:     ReasoningLevelsForConfig(cfg),
		ReasoningEffort:     firstNonEmpty(cfg.ReasoningEffort, cfg.DefaultReasoningEffort),
		FastSupported:       SupportsSpeedMode(cfg, "fast"),
		ContextWindowTokens: cfg.ContextWindowTokens,
	}
}

// DedupeChoices removes duplicate or empty model identities.
func DedupeChoices(choices []Choice) []Choice {
	if len(choices) == 0 {
		return nil
	}
	out := make([]Choice, 0, len(choices))
	seen := map[string]struct{}{}
	for _, choice := range choices {
		id := strings.ToLower(strings.TrimSpace(choice.ID))
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, choice)
	}
	return out
}

// DedupeNonEmptyStrings removes case-insensitive duplicates and empty values.
func DedupeNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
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

// FirstNonEmptyAPI returns the first specified API dialect.
func FirstNonEmptyAPI(values ...model.APIType) model.APIType {
	for _, value := range values {
		if strings.TrimSpace(string(value)) != "" {
			return value
		}
	}
	return ""
}

// FirstNonEmptyAuthType returns the first specified authentication scheme.
func FirstNonEmptyAuthType(values ...model.AuthType) model.AuthType {
	for _, value := range values {
		if strings.TrimSpace(string(value)) != "" {
			return value
		}
	}
	return ""
}

// FirstNonNilHTTPClient returns the first configured HTTP client.
func FirstNonNilHTTPClient(values ...*http.Client) *http.Client {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func normalizedConfigBaseURL(baseURL string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
}

func sanitizeConfigIDPart(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if ok {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func shortConfigHash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "default"
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:10]
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
