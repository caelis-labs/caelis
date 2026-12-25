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
	ClientVersion         string
	FallbackContextWindow int
	OverrideContextWindow int
}

// BuildModel constructs an SDK model from a complete Control configuration.
// OverrideContextWindow wins over the configured and host fallback values.
func BuildModel(cfg Config, opts ModelBuildOptions) (ModelResolution, error) {
	cfg = NormalizeConfig(cfg)
	effectiveContextWindow := opts.FallbackContextWindow
	effectiveMaxInput := 0
	if cfg.ContextWindowTokens > 0 {
		effectiveContextWindow = cfg.ContextWindowTokens
		if cfg.MaxInputTokens > 0 && cfg.MaxInputTokens <= effectiveContextWindow {
			effectiveMaxInput = cfg.MaxInputTokens
		}
	}
	if opts.OverrideContextWindow > 0 {
		effectiveContextWindow = opts.OverrideContextWindow
		if opts.OverrideContextWindow != cfg.ContextWindowTokens {
			effectiveMaxInput = 0
		}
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
		ImageInput:              ModelSupportsImages(cfg),
		AudioInput:              ModelSupportsAudio(cfg),
		ReasoningLevels:         append([]string(nil), cfg.ReasoningLevels...),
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
		minimum = modelcatalog.LowestReasoningEffort(ReasoningLevelsForConfig(cfg))
	}
	return ModelResolution{
		MinimumReasoningEffort: minimum,
		Model:                  llm,
		ReasoningEffort:        cfg.ReasoningEffort,
		DefaultReasoningEffort: cfg.DefaultReasoningEffort,
	}, nil
}
