package modelconfig

import (
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

// ModelResolution is the fully constructed SDK model and its Control-selected
// reasoning defaults.
type ModelResolution struct {
	Model                  model.LLM
	ReasoningEffort        string
	DefaultReasoningEffort string
	// MinimumReasoningEffort excludes the no-selector profile placeholder.
	MinimumReasoningEffort string
}

// ModelBuildOptions supplies the Host build identity and context-window policy.
type ModelBuildOptions struct {
	Catalog               *modelcatalog.Store
	ClientVersion         string
	FallbackContextWindow int
	OverrideContextWindow int
}

// WorkingWindow returns the channel recommendation already accepted at
// connection time, optionally overridden by a local preference.
// ChatGPT discovery has already applied effective_context_window_percent.
func (cfg Config) WorkingWindow() int {
	return cfg.workingWindow(cfg.ContextWindowTokens)
}

func (cfg Config) workingWindow(window int) int {
	preferred := cfg.WorkingWindowTokens
	if preferred <= 0 {
		preferred = cfg.RecommendedWindowTokens
	}
	if preferred > 0 && (window <= 0 || preferred < window) {
		return preferred
	}
	return window
}

// BuildModel constructs an SDK model from a complete Control configuration.
// OverrideContextWindow wins over the configured and host fallback values.
func BuildModel(cfg Config, opts ModelBuildOptions) (ModelResolution, error) {
	cfg = NormalizeConfigWithCatalog(opts.Catalog, cfg)
	effectiveContextWindow := opts.FallbackContextWindow
	effectiveMaxInput := 0
	if cfg.ContextWindowTokens > 0 {
		effectiveContextWindow = cfg.ContextWindowTokens
		if cfg.MaxInputTokens > 0 && cfg.MaxInputTokens <= effectiveContextWindow {
			effectiveMaxInput = cfg.MaxInputTokens
		} else if !cfg.CapabilitiesPinned && opts.Catalog != nil {
			if caps, ok := lookupCatalogCapabilities(opts.Catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model); ok &&
				caps.MaxInputTokens > 0 && caps.ContextWindowTokens == effectiveContextWindow && caps.MaxInputTokens <= effectiveContextWindow {
				effectiveMaxInput = caps.MaxInputTokens
			}
		}
	} else if effectiveContextWindow <= 0 && opts.Catalog != nil {
		restored := RestoreSavedCapabilitiesWithCatalog(opts.Catalog, cfg)
		if restored.ContextWindowTokens > 0 {
			effectiveContextWindow = restored.ContextWindowTokens
			if restored.MaxInputTokens > 0 && restored.MaxInputTokens <= effectiveContextWindow {
				effectiveMaxInput = restored.MaxInputTokens
			}
		}
	}
	effectiveContextWindow = cfg.workingWindow(effectiveContextWindow)
	if opts.OverrideContextWindow > 0 {
		effectiveContextWindow = opts.OverrideContextWindow
		if opts.OverrideContextWindow != cfg.ContextWindowTokens {
			effectiveMaxInput = 0
		}
	}
	reasoningLevels := ReasoningLevelsForConfigWithCatalog(opts.Catalog, cfg)
	defaultReasoningEffort := cfg.DefaultReasoningEffort
	if defaultReasoningEffort == "" && cfg.ReasoningMode != modelcatalog.ReasoningModeNone {
		defaultReasoningEffort = DefaultReasoningEffortForConfigWithCatalog(opts.Catalog, cfg)
	}
	llm, err := providers.New(providers.Config{
		Provider:                cfg.Provider,
		API:                     cfg.API,
		Model:                   cfg.Model,
		BaseURL:                 cfg.BaseURL,
		Headers:                 providerAttributionHeaders(cfg.API),
		UserAgent:               providerUserAgent(opts.ClientVersion),
		HTTPClient:              cfg.HTTPClient,
		Timeout:                 cfg.Timeout,
		StreamFirstEventTimeout: cfg.StreamFirstEventTimeout,
		MaxOutputTok:            cfg.MaxOutputTok,
		ContextWindowTokens:     effectiveContextWindow,
		MaxInputTokens:          effectiveMaxInput,
		ImageInput:              ModelSupportsImagesWithCatalog(opts.Catalog, cfg),
		AudioInput:              ModelSupportsAudioWithCatalog(opts.Catalog, cfg),
		ReasoningLevels:         reasoningLevels,
		ReasoningMode:           cfg.ReasoningMode,
		Auth: providers.AuthConfig{
			Type:      cfg.AuthType,
			Token:     cfg.Token,
			HeaderKey: cfg.HeaderKey,
		},
	})
	if err != nil {
		return ModelResolution{}, err
	}
	var minimum string
	switch modelcatalog.NormalizeReasoningMode(cfg.ReasoningMode) {
	case modelcatalog.ReasoningModeToggle, modelcatalog.ReasoningModeEffort, modelcatalog.ReasoningModeFixed:
		// A connection may narrow a toggle model's choices to exclude "none".
		minimum = modelcatalog.LowestReasoningEffort(reasoningLevels)
	}
	return ModelResolution{
		MinimumReasoningEffort: minimum,
		Model:                  llm,
		ReasoningEffort:        cfg.ReasoningEffort,
		DefaultReasoningEffort: defaultReasoningEffort,
	}, nil
}
