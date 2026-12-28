package modelconfig

import (
	"context"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

// catalogProviderFor returns the connection's normalized provider namespace.
func catalogProviderFor(provider string) string {
	if template, ok := LookupProvider(provider); ok {
		return template.Provider
	}
	return strings.ToLower(strings.TrimSpace(provider))
}

// isOfficialOpenAIOrChatGPTEndpoint reports whether the configured endpoint is
// the verified official OpenAI Responses or ChatGPT subscription endpoint.
// Channel-specific specials such as Fast service tier and ChatGPT reasoning
// tiers apply exclusively to these official routes.
func isOfficialOpenAIOrChatGPTEndpoint(provider string, api model.APIType, baseURL string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	normalizedBase := NormalizeBaseURL(baseURL)
	switch api {
	case model.APIChatGPT:
		return provider == "chatgpt" && (normalizedBase == "" || normalizedBase == NormalizeBaseURL(ChatGPTOAuthBaseURL))
	case model.APIOpenAI:
		return provider == "openai" && (normalizedBase == "" || normalizedBase == NormalizeBaseURL("https://api.openai.com/v1"))
	default:
		return false
	}
}

func isOfficialOpenAIBaseURL(baseURL string, allowEmpty bool) bool {
	normalized := NormalizeBaseURL(baseURL)
	if normalized == "" {
		return allowEmpty
	}
	return normalized == NormalizeBaseURL("https://api.openai.com/v1")
}

// isDirectVendorChannel reports whether provider/api/baseURL connects directly
// to one model vendor rather than through a multi-vendor proxy, gateway, or
// third-party compatible endpoint. Proxy and third-party endpoints (including
// openai/APIOpenAI configured with a non-official baseURL) require explicit or
// connection-declared audio support before enabling Listen (#480).
func isDirectVendorChannel(provider string, api model.APIType, baseURL string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch {
	case provider == "chatgpt" || api == model.APIChatGPT:
		return isOfficialOpenAIBaseURL(baseURL, true)
	case provider == "openai" || api == model.APIOpenAI:
		return isOfficialOpenAIBaseURL(baseURL, true)
	case api == model.APIOpenAIResponses:
		return provider != "magpie" && isOfficialOpenAIBaseURL(baseURL, false)
	}
	switch provider {
	case "xai", "grok", "deepseek", "xiaomi", "mimo", XiaomiTokenPlanCNAlias,
		"anthropic", "gemini", "minimax", "volcengine":
		return true
	}
	return api == model.APIXAIResponses ||
		api == model.APIDeepSeek || api == model.APIMimo || api == model.APIAnthropic ||
		api == model.APIGemini || api == model.APIMiniMax ||
		api == model.APIVolcengine || api == model.APIVolcengineCoding
}

func catalogLookupOptions(provider string, api model.APIType, baseURL string) modelcatalog.LookupOptions {
	provider = strings.ToLower(strings.TrimSpace(provider))
	return modelcatalog.LookupOptions{
		Channel:              provider,
		API:                  string(api),
		AllowChannelSpecials: isOfficialOpenAIOrChatGPTEndpoint(provider, api, baseURL),
	}
}

// lookupCatalogCapabilities reads canonical model metadata strictly without
// network I/O (in-memory/disk models.dev cache -> lightweight built-in).
func lookupCatalogCapabilities(catalog *modelcatalog.Store, provider string, api model.APIType, baseURL string, modelName string) (modelcatalog.ModelCapabilities, bool) {
	opts := catalogLookupOptions(provider, api, baseURL)
	if catalog != nil {
		return catalog.Lookup(modelName, opts)
	}
	return offlineCatalogLookup(modelName, opts)
}

var offlineCatalogStore = modelcatalog.NewStore(modelcatalog.StoreOptions{DisableRemote: true})

func offlineCatalogLookup(modelName string, opts modelcatalog.LookupOptions) (modelcatalog.ModelCapabilities, bool) {
	return offlineCatalogStore.Lookup(modelName, opts)
}

// Only request enrichment for a selected model with a trusted catalog key.
func ensureCatalogForConnect(ctx context.Context, catalog *modelcatalog.Store, provider string, api model.APIType, name string) {
	if key, ok := modelcatalog.ResolveCanonicalKey(provider, string(api), name); ok {
		catalog.Ensure(ctx, key)
	}
}

// connectionCapabilityDeclaration holds optional metadata reported directly by
// a provider endpoint during live discovery (such as ChatGPT or Magpie /v1/models).
type connectionCapabilityDeclaration struct {
	ContextWindowTokens    int
	MaxInputTokens         int
	MaxOutputTokens        int
	ImageInput             *bool
	AudioInput             *bool
	Reasoning              *bool
	ReasoningLevels        []string // nil = undeclared; non-nil empty = explicitly none
	DefaultReasoningEffort string
}

// resolveModelDefaults implements the unified capability and limit precedence:
//  1. Connection declarations (declared)
//  2. Live/cached models.dev catalog (via trusted exact canonical key)
//  3. Lightweight built-in catalog + official channel specials
//  4. Safe conservative defaults
//
// Explicit user field settings (ModelSelection / persisted Config) are applied
// above this layer. Channel and wire constraints (including the #480 Listen
// boundary and official-endpoint Fast/reasoning specials) are strictly enforced.
func resolveModelDefaults(
	catalog *modelcatalog.Store,
	providerInput string,
	api model.APIType,
	baseURL string,
	modelName string,
	declared connectionCapabilityDeclaration,
) (ModelDefaults, bool) {
	template, hasTemplate := LookupProvider(providerInput)
	provider := strings.ToLower(strings.TrimSpace(providerInput))
	if hasTemplate {
		provider = template.Provider
		if api == "" {
			if endpoint, found := EndpointForBaseURL(template, baseURL); found && endpoint.API != "" {
				api = endpoint.API
			} else {
				api = template.API
			}
		}
	}
	if api == "" {
		api = defaultAPIForEndpoint(provider, baseURL)
	}
	if judgmentAPI(api) {
		return judgmentDefaults(), true
	}

	var fallback CatalogFallback
	if key, ok := modelcatalog.ResolveCanonicalKey(provider, string(api), modelName); ok && !catalog.HasExact(key) {
		fallback = CatalogFallback{
			Window:    declared.ContextWindowTokens <= 0,
			Input:     declared.MaxInputTokens <= 0,
			Output:    declared.MaxOutputTokens <= 0,
			Limit:     declared.MaxOutputTokens <= 0,
			Reasoning: declared.ReasoningLevels == nil && declared.Reasoning == nil,
			Image:     declared.ImageInput == nil,
			Audio:     declared.AudioInput == nil && isDirectVendorChannel(provider, api, baseURL),
			Speed:     isOfficialOpenAIOrChatGPTEndpoint(provider, api, baseURL),
		}
	}
	caps, known := lookupCatalogCapabilities(catalog, provider, api, baseURL, modelName)

	// 1. Reasoning controls: connection declaration > catalog > safe none.
	var (
		reasoningMode          string
		reasoningLevels        []string
		defaultReasoningEffort string
		effectiveReasoning     bool
	)
	switch {
	case declared.ReasoningLevels != nil:
		reasoningLevels = NormalizeReasoningLevels(declared.ReasoningLevels)
		if len(reasoningLevels) > 0 {
			reasoningMode = modelcatalog.ReasoningModeEffort
			defaultReasoningEffort = modelcatalog.NormalizeReasoningEffort(declared.DefaultReasoningEffort)
			if !slices.Contains(reasoningLevels, defaultReasoningEffort) {
				defaultReasoningEffort = modelcatalog.PreferredReasoningEffort(reasoningLevels)
			}
			effectiveReasoning = true
		} else {
			reasoningMode = modelcatalog.ReasoningModeNone
			effectiveReasoning = declared.Reasoning != nil && *declared.Reasoning
		}
	case declared.Reasoning != nil && !*declared.Reasoning:
		reasoningMode = modelcatalog.ReasoningModeNone
		effectiveReasoning = false
	case known:
		reasoningMode = modelcatalog.NormalizeReasoningMode(caps.ReasoningMode)
		if reasoningMode == "" {
			reasoningMode = modelcatalog.ReasoningModeNone
		}
		reasoningLevels = NormalizeReasoningLevels(modelcatalog.ReasoningLevelsFromCapabilities(caps))
		defaultReasoningEffort = modelcatalog.NormalizeReasoningEffort(caps.DefaultReasoningEffort)
		effectiveReasoning = caps.SupportsReasoning || (declared.Reasoning != nil && *declared.Reasoning)
	default:
		reasoningMode = modelcatalog.ReasoningModeNone
		effectiveReasoning = declared.Reasoning != nil && *declared.Reasoning
	}

	// 2. Context window & distinct input ceiling.
	contextWindow := declared.ContextWindowTokens
	if contextWindow <= 0 && known {
		contextWindow = caps.ContextWindowTokens
	}
	if contextWindow <= 0 && hasTemplate {
		contextWindow = template.DefaultContextWindowTokens
	}
	if contextWindow <= 0 {
		contextWindow = modelcatalog.DefaultModelCapabilities().ContextWindowTokens
	}

	maxInput := 0
	switch {
	case declared.MaxInputTokens > 0:
		maxInput = declared.MaxInputTokens
	case declared.ContextWindowTokens > 0:
		if known && caps.MaxInputTokens > 0 && caps.ContextWindowTokens == declared.ContextWindowTokens {
			maxInput = caps.MaxInputTokens
		}
	case known && caps.MaxInputTokens > 0:
		maxInput = caps.MaxInputTokens
	}
	if maxInput > 0 && contextWindow > 0 && maxInput > contextWindow {
		maxInput = contextWindow
	}

	// 3. Hard output ceiling vs default per-request output budget.
	maxOutputLimit := declared.MaxOutputTokens
	if maxOutputLimit <= 0 && known {
		maxOutputLimit = caps.MaxOutputTokens
	}

	var defaultMaxOutput int
	switch {
	case declared.MaxOutputTokens > 0 && maxInput > 0 && contextWindow > 0 && maxInput+declared.MaxOutputTokens <= contextWindow:
		defaultMaxOutput = declared.MaxOutputTokens
	case declared.MaxOutputTokens > 0 && api == model.APIChatGPT:
		// Respect ChatGPT account-declared output ceilings without forcing a 32k cap.
		defaultMaxOutput = declared.MaxOutputTokens
	case known && caps.DefaultMaxOutputTokens > 0:
		defaultMaxOutput = caps.DefaultMaxOutputTokens
		if maxOutputLimit > 0 && defaultMaxOutput > maxOutputLimit {
			defaultMaxOutput = maxOutputLimit
		}
	case maxOutputLimit > 0:
		defaultMaxOutput = modelcatalog.SuggestedDefaultMaxOutputTokens(contextWindow, maxInput, maxOutputLimit, effectiveReasoning)
	case hasTemplate && template.DefaultMaxOutputTokens > 0:
		defaultMaxOutput = template.DefaultMaxOutputTokens
	default:
		defaultMaxOutput = modelcatalog.SuggestedDefaultMaxOutputTokens(contextWindow, maxInput, 0, effectiveReasoning)
	}
	if contextWindow > 0 && defaultMaxOutput >= contextWindow {
		defaultMaxOutput = max(1, contextWindow/4)
	}

	// 4. Image input modality.
	var imageInput *bool
	switch {
	case declared.ImageInput != nil:
		imageInput = cloneBoolPointer(declared.ImageInput)
	case known && caps.ImageInputKnown:
		imageInput = boolPointer(caps.SupportsImages)
	case api == model.APIChatGPT:
		imageInput = boolPointer(false)
	}

	// 5. Audio input modality (preserving the #480 Listen boundary):
	//    - Connection declarations always record model-level audio metadata
	//      (execution still enforces providers.SupportsAudioInput(api)).
	//    - Direct vendor channels may fill from exact catalog entries.
	//    - Proxy, gateway, custom, and hidden channels do not auto-enable
	//      audio without an explicit setting or connection declaration.
	var audioInput *bool
	switch {
	case declared.AudioInput != nil:
		audioInput = cloneBoolPointer(declared.AudioInput)
	case isDirectVendorChannel(provider, api, baseURL):
		if known && caps.AudioInputKnown {
			audioInput = boolPointer(caps.SupportsAudio)
		} else if api == model.APIChatGPT {
			audioInput = boolPointer(false)
		}
	}

	// 6. Request speed modes (official OpenAI / ChatGPT endpoints only).
	var speedModes []modelcatalog.SpeedMode
	if isOfficialOpenAIOrChatGPTEndpoint(provider, api, baseURL) && known && len(caps.SpeedModes) > 0 {
		speedModes = append([]modelcatalog.SpeedMode(nil), caps.SpeedModes...)
	}

	return ModelDefaults{
		fallback:               fallback,
		ContextWindowTokens:    contextWindow,
		MaxInputTokens:         maxInput,
		MaxOutputTokens:        defaultMaxOutput,
		MaxOutputLimit:         maxOutputLimit,
		ReasoningLevels:        reasoningLevels,
		ReasoningMode:          reasoningMode,
		DefaultReasoningEffort: defaultReasoningEffort,
		ImageInput:             imageInput,
		AudioInput:             audioInput,
		SpeedModes:             speedModes,
	}, known
}

// ReasoningLevelsForConfig returns endpoint-scoped catalog reasoning choices.
func ReasoningLevelsForConfig(cfg Config) []string {
	return ReasoningLevelsForConfigWithCatalog(nil, cfg)
}

// ReasoningLevelsForConfigWithCatalog resolves reasoning choices using an
// optional offline catalog store without network I/O.
func ReasoningLevelsForConfigWithCatalog(catalog *modelcatalog.Store, cfg Config) []string {
	cfg = NormalizeConfigWithCatalog(catalog, cfg)
	if cfg.ReasoningMode == modelcatalog.ReasoningModeNone {
		return nil
	}
	if cfg.ReasoningLevels != nil || cfg.CapabilitiesPinned {
		return NormalizeReasoningLevels(cfg.ReasoningLevels)
	}
	caps, ok := lookupCatalogCapabilities(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model)
	if !ok {
		return nil
	}
	return NormalizeReasoningLevels(modelcatalog.ReasoningLevelsFromCapabilities(caps))
}

// DefaultReasoningEffortForConfig returns the endpoint-scoped catalog default.
func DefaultReasoningEffortForConfig(cfg Config) string {
	return DefaultReasoningEffortForConfigWithCatalog(nil, cfg)
}

// DefaultReasoningEffortForConfigWithCatalog resolves the default reasoning
// effort using an optional offline catalog store without network I/O.
func DefaultReasoningEffortForConfigWithCatalog(catalog *modelcatalog.Store, cfg Config) string {
	cfg = NormalizeConfigWithCatalog(catalog, cfg)
	if cfg.ReasoningMode == modelcatalog.ReasoningModeNone {
		return ""
	}
	if cfg.CapabilitiesPinned || cfg.DefaultReasoningEffort != "" || cfg.ReasoningEffort != "" {
		return modelcatalog.NormalizeReasoningEffort(firstNonEmpty(cfg.DefaultReasoningEffort, cfg.ReasoningEffort))
	}
	caps, ok := lookupCatalogCapabilities(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model)
	if !ok {
		return ""
	}
	return caps.DefaultReasoningEffort
}

// ModelSupportsImages reports endpoint-scoped catalog image-input support.
// Accepted configuration capabilities remain stable across directory updates.
func ModelSupportsImages(cfg Config) bool {
	return ModelSupportsImagesWithCatalog(nil, cfg)
}

// ModelSupportsImagesWithCatalog resolves image-input support using an optional
// already-loaded catalog store strictly without network I/O.
func ModelSupportsImagesWithCatalog(catalog *modelcatalog.Store, cfg Config) bool {
	capability := ModelImageInputWithCatalog(catalog, cfg)
	return capability != nil && *capability
}

// ModelImageInput returns the same endpoint-scoped declaration used for model
// assembly. Nil means unknown, distinct from an explicit text-only declaration.
// Saved capabilities take precedence over current onboarding defaults.
func ModelImageInput(cfg Config) *bool {
	return ModelImageInputWithCatalog(nil, cfg)
}

// ModelImageInputWithCatalog resolves image-input support using an optional
// already-loaded catalog store without network I/O.
func ModelImageInputWithCatalog(catalog *modelcatalog.Store, cfg Config) *bool {
	if cfg.ImageInput != nil {
		value := *cfg.ImageInput
		return &value
	}
	if cfg.CapabilitiesPinned {
		return nil
	}
	if IsJudgment(cfg) {
		return boolPointer(false)
	}
	defaults, known := resolveModelDefaults(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model, connectionCapabilityDeclaration{})
	if known && defaults.ImageInput != nil {
		return defaults.ImageInput
	}
	return RestoreSavedCapabilitiesWithCatalog(catalog, cfg).ImageInput
}

func selectableModelDetail(catalog *modelcatalog.Store, provider string, api model.APIType, baseURL string, modelName string) string {
	template, ok := LookupProvider(provider)
	if !ok {
		return "suggested model"
	}
	caps, known := lookupCatalogCapabilities(catalog, template.Provider, api, baseURL, modelName)
	if !known {
		return "suggested model"
	}
	parts := []string{"native preset"}
	if caps.SupportsReasoning {
		parts = append(parts, "reasoning")
	}
	if caps.SupportsToolCalls {
		parts = append(parts, "tools")
	}
	return strings.Join(parts, " · ")
}

// ModelSupportsAudio reports whether the configured model declares audio-input
// support and uses an API transport that can send inline audio.
func ModelSupportsAudio(cfg Config) bool {
	return ModelSupportsAudioWithCatalog(nil, cfg)
}

// ModelSupportsAudioWithCatalog reports whether cfg supports inline audio on
// its configured wire transport using an optional offline catalog lookup.
func ModelSupportsAudioWithCatalog(catalog *modelcatalog.Store, cfg Config) bool {
	cfg = NormalizeConfigWithCatalog(catalog, cfg)
	if !providers.SupportsAudioInput(cfg.API) {
		return false
	}
	capability := ModelAudioInputWithCatalog(catalog, cfg)
	return capability != nil && *capability
}

// ModelAudioInput returns the endpoint-scoped audio-input declaration used for
// model assembly. Nil means unknown, distinct from an explicit non-audio
// declaration. Saved capabilities take precedence over current onboarding defaults.
func ModelAudioInput(cfg Config) *bool {
	return ModelAudioInputWithCatalog(nil, cfg)
}

// ModelAudioInputWithCatalog resolves audio-input metadata without network I/O.
func ModelAudioInputWithCatalog(catalog *modelcatalog.Store, cfg Config) *bool {
	if cfg.AudioInput != nil {
		value := *cfg.AudioInput
		return &value
	}
	if cfg.CapabilitiesPinned {
		return nil
	}
	if IsJudgment(cfg) {
		return boolPointer(false)
	}
	defaults, known := resolveModelDefaults(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model, connectionCapabilityDeclaration{})
	if known && defaults.AudioInput != nil {
		return defaults.AudioInput
	}
	return RestoreSavedCapabilitiesWithCatalog(catalog, cfg).AudioInput
}

func containsModality(modalities []string, target string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(strings.TrimSpace(modality), target) {
			return true
		}
	}
	return false
}
