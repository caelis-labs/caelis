package modelconfig

import "github.com/caelis-labs/caelis/control/modelcatalog"

// CatalogFallback records provenance independently of values. An account
// declaration or selection can explicitly choose false, none or an empty list.
type CatalogFallback struct {
	Window    bool `json:"window,omitempty"`
	Input     bool `json:"input,omitempty"`
	Output    bool `json:"output,omitempty"`
	Limit     bool `json:"limit,omitempty"`
	Reasoning bool `json:"reasoning,omitempty"`
	Image     bool `json:"image,omitempty"`
	Audio     bool `json:"audio,omitempty"`
	Speed     bool `json:"speed,omitempty"`
}

func (f CatalogFallback) forSelection(s ModelSelection) CatalogFallback {
	f.Window = f.Window && s.ContextWindowTokens <= 0
	f.Output = f.Output && s.MaxOutputTokens <= 0
	f.Reasoning = f.Reasoning && s.ReasoningLevels == nil && s.ReasoningEffort == ""
	f.Image = f.Image && s.ImageInput == nil
	f.Audio = f.Audio && s.AudioInput == nil
	return f
}

// CompleteCatalogFallback upgrades only generated defaults against the
// configuration store's offline snapshot, after merging the real endpoint.
// Never call this from runtime hydration or placement resolution.
func CompleteCatalogFallback(catalog *modelcatalog.Store, cfg Config) Config {
	f := cfg.CatalogFallback
	if f == (CatalogFallback{}) || !cfg.CapabilitiesPinned {
		return cfg
	}
	key, ok := modelcatalog.ResolveCanonicalKey(cfg.Provider, string(cfg.API), cfg.Model)
	if !ok || !catalog.HasExact(key) {
		return cfg
	}
	var declared connectionCapabilityDeclaration
	if !f.Window {
		declared.ContextWindowTokens = cfg.ContextWindowTokens
	}
	if !f.Input {
		declared.MaxInputTokens = cfg.MaxInputTokens
	}
	if !f.Limit {
		declared.MaxOutputTokens = cfg.MaxOutputLimit
	}
	d, _ := resolveModelDefaults(catalog, cfg.Provider, cfg.API, cfg.BaseURL, cfg.Model, declared)
	if f.Window {
		cfg.ContextWindowTokens = d.ContextWindowTokens
	}
	if f.Input {
		cfg.MaxInputTokens = d.MaxInputTokens
	}
	if f.Output {
		cfg.MaxOutputTok = d.MaxOutputTokens
	}
	if f.Limit {
		cfg.MaxOutputLimit = d.MaxOutputLimit
	}
	if f.Reasoning {
		cfg.ReasoningMode, cfg.ReasoningLevels = d.ReasoningMode, d.ReasoningLevels
		cfg.DefaultReasoningEffort, cfg.ReasoningEffort = d.DefaultReasoningEffort, d.DefaultReasoningEffort
	}
	if f.Image {
		cfg.ImageInput = d.ImageInput
	}
	if f.Audio {
		cfg.AudioInput = d.AudioInput
	}
	if f.Speed {
		cfg.SpeedModes = d.SpeedModes
	}
	cfg.CatalogFallback = CatalogFallback{}
	return cfg
}
