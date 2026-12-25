package modelconfig

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

// Control reads these protocol/address defaults only for saved configurations.
// They are not onboarding templates or a model directory. Remove this adapter
// when the minimum supported configuration persists explicit endpoint protocols,
// authentication and capabilities.
var savedProviderDefaults = map[string]ProviderTemplate{
	"typesafe":                    {API: APISystemOne, AuthType: model.AuthBearerToken, DefaultBaseURL: "https://api.typesafe.ai/v1"},
	"openai":                      {API: model.APIOpenAI, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://api.openai.com/v1"},
	"openai-compatible":           {API: model.APIOpenAICompatible, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://api.openai.com/v1"},
	"openai-responses-compatible": {API: model.APIOpenAIResponses, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://api.openai.com/v1"},
	"openrouter":                  {API: model.APIOpenRouter, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://openrouter.ai/api/v1"},
	"gemini":                      {API: model.APIGemini, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://generativelanguage.googleapis.com/v1beta"},
	"anthropic":                   {API: model.APIAnthropic, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://api.anthropic.com"},
	"anthropic-compatible":        {API: model.APIAnthropicCompatible, AuthType: model.AuthAPIKey, DefaultBaseURL: "https://api.anthropic.com"},
	"minimax":                     {API: model.APIMiniMax, AuthType: model.AuthBearerToken, DefaultBaseURL: "https://api.minimaxi.com/anthropic"},
	"volcengine": {API: model.APIVolcengine, AuthType: model.AuthAPIKey, DefaultEndpointID: "standard", DefaultBaseURL: "https://ark.cn-beijing.volces.com/api/v3", Endpoints: []EndpointTemplate{
		{ID: "standard", BaseURL: "https://ark.cn-beijing.volces.com/api/v3", API: model.APIVolcengine},
		{ID: "coding-plan", BaseURL: "https://ark.cn-beijing.volces.com/api/coding/v3", API: model.APIVolcengineCoding},
	}},
	"ollama": {Endpoints: []EndpointTemplate{{ID: "cloud", BaseURL: "https://ollama.com", API: model.APIOllama, AuthType: model.AuthAPIKey}}},
}

// RestoreSavedCapabilities fills omitted saved fields with unified canonical
// metadata or lightweight protocol defaults without network I/O. It preserves
// explicit capabilities, limits, IDs, and credentials; retired providers cannot
// be used to assemble new connections.
func RestoreSavedCapabilities(cfg Config) Config {
	return RestoreSavedCapabilitiesWithCatalog(nil, cfg)
}

// RestoreSavedCapabilitiesWithCatalog fills omitted saved fields using an
// optional already-loaded catalog store strictly without network I/O.
// Explicit saved fields (including false, reasoning_mode="none", and explicit
// numeric overrides) are preserved, and channel/transport boundaries (such as
// third-party baseURL audio guards and official-endpoint Fast limits) remain
// strictly enforced.
func RestoreSavedCapabilitiesWithCatalog(catalog *modelcatalog.Store, cfg Config) Config {
	api := FirstNonEmptyAPI(cfg.API, defaultAPIForEndpoint(cfg.Provider, cfg.BaseURL))
	if cfg.CapabilitiesPinned || api == "" || judgmentAPI(api) {
		return cfg
	}
	caps, known := lookupCatalogCapabilities(catalog, cfg.Provider, api, cfg.BaseURL, cfg.Model)
	if cfg.ContextWindowTokens <= 0 {
		cfg.ContextWindowTokens = modelcatalog.DefaultModelCapabilities().ContextWindowTokens
		if template, ok := LookupProvider(cfg.Provider); ok && template.DefaultContextWindowTokens > 0 {
			cfg.ContextWindowTokens = template.DefaultContextWindowTokens
		}
		if known && caps.ContextWindowTokens > 0 {
			cfg.ContextWindowTokens = caps.ContextWindowTokens
		}
	}
	if cfg.MaxInputTokens <= 0 && known && caps.MaxInputTokens > 0 && cfg.ContextWindowTokens == caps.ContextWindowTokens {
		cfg.MaxInputTokens = caps.MaxInputTokens
	}
	if cfg.MaxOutputLimit <= 0 && known && caps.MaxOutputTokens > 0 {
		cfg.MaxOutputLimit = caps.MaxOutputTokens
	}
	if cfg.ReasoningMode == "" {
		cfg.ReasoningMode = modelcatalog.ReasoningModeNone
		if len(cfg.ReasoningLevels) > 0 || (cfg.ReasoningEffort != "" && cfg.ReasoningEffort != "none") {
			cfg.ReasoningMode = modelcatalog.ReasoningModeEffort
		} else if known && cfg.ReasoningLevels == nil {
			cfg.ReasoningMode = caps.ReasoningMode
			cfg.ReasoningLevels = modelcatalog.ReasoningLevelsFromCapabilities(caps)
		}
	} else if cfg.ReasoningMode != modelcatalog.ReasoningModeNone && cfg.ReasoningLevels == nil && known {
		cfg.ReasoningLevels = modelcatalog.ReasoningLevelsFromCapabilities(caps)
	}
	if cfg.DefaultReasoningEffort == "" && cfg.ReasoningMode != modelcatalog.ReasoningModeNone {
		cfg.DefaultReasoningEffort = cfg.ReasoningEffort
		if cfg.DefaultReasoningEffort == "" && known {
			cfg.DefaultReasoningEffort = caps.DefaultReasoningEffort
		}
		if cfg.DefaultReasoningEffort == "" && len(cfg.ReasoningLevels) > 0 {
			cfg.DefaultReasoningEffort = modelcatalog.PreferredReasoningEffort(cfg.ReasoningLevels)
		}
	}
	if cfg.MaxOutputTok <= 0 {
		if known {
			effectiveReasoning := cfg.ReasoningMode != modelcatalog.ReasoningModeNone || caps.SupportsReasoning
			switch {
			case caps.DefaultMaxOutputTokens > 0:
				cfg.MaxOutputTok = caps.DefaultMaxOutputTokens
				if cfg.MaxOutputLimit > 0 && cfg.MaxOutputTok > cfg.MaxOutputLimit {
					cfg.MaxOutputTok = cfg.MaxOutputLimit
				}
			default:
				cfg.MaxOutputTok = modelcatalog.SuggestedDefaultMaxOutputTokens(
					cfg.ContextWindowTokens,
					cfg.MaxInputTokens,
					cfg.MaxOutputLimit,
					effectiveReasoning,
				)
			}
			if cfg.ContextWindowTokens > 0 && cfg.MaxOutputTok >= cfg.ContextWindowTokens {
				cfg.MaxOutputTok = max(1, cfg.ContextWindowTokens/4)
			}
		} else {
			// Older writers omitted 4096 when no model catalog entry existed.
			cfg.MaxOutputTok = 4096
		}
	}
	if cfg.ImageInput == nil {
		if known && caps.ImageInputKnown {
			cfg.ImageInput = boolPointer(caps.SupportsImages)
		} else {
			switch api {
			case model.APIGemini, model.APIAnthropic, model.APIXAIResponses:
				cfg.ImageInput = boolPointer(true)
			}
		}
	}
	if cfg.AudioInput == nil && isDirectVendorChannel(cfg.Provider, api, cfg.BaseURL) && known && caps.AudioInputKnown {
		cfg.AudioInput = boolPointer(caps.SupportsAudio)
	}
	if cfg.SpeedModes == nil && isOfficialOpenAIOrChatGPTEndpoint(cfg.Provider, api, cfg.BaseURL) {
		if known && len(caps.SpeedModes) > 0 {
			cfg.SpeedModes = append([]modelcatalog.SpeedMode(nil), caps.SpeedModes...)
		} else if api == model.APIOpenAI && !known && strings.HasPrefix(strings.ToLower(cfg.Model), "gpt-5.") && !strings.HasSuffix(strings.ToLower(cfg.Model), "-pro") {
			cfg.SpeedModes = []modelcatalog.SpeedMode{{Level: "fast", Description: "Faster responses, increased usage"}}
		}
	}
	return cfg
}
