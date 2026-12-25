package modelcatalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
)

//go:embed catalog.json
var catalogJSON []byte

type channelOverride struct {
	ReasoningMode          string      `json:"reasoning_mode,omitempty"`
	ReasoningEfforts       []string    `json:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort string      `json:"default_reasoning_effort,omitempty"`
	SpeedModes             []SpeedMode `json:"speed_modes,omitempty"`
}

type catalogEntry struct {
	Provider            string                     `json:"provider"`
	Model               string                     `json:"model"`
	RecommendedChannels []string                   `json:"recommended_channels,omitempty"`
	ChannelOverrides    map[string]channelOverride `json:"channel_overrides,omitempty"`
	ModelCapabilities
}

type builtinCatalog struct {
	entries []catalogEntry
	byKey   map[string]*catalogEntry
}

var builtin = loadBuiltinCatalog()

func loadBuiltinCatalog() builtinCatalog {
	var entries []catalogEntry
	decoder := json.NewDecoder(bytes.NewReader(catalogJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		panic(err)
	}
	byKey := make(map[string]*catalogEntry, len(entries))
	for i := range entries {
		e := &entries[i]
		e.Provider = strings.ToLower(strings.TrimSpace(e.Provider))
		e.Model = strings.ToLower(strings.TrimSpace(e.Model))
		e.ImageInputKnown = true
		e.AudioInputKnown = true
		normalizeModelCapabilitiesReasoning(&e.ModelCapabilities)
		byKey[e.Provider+"/"+e.Model] = e
	}
	return builtinCatalog{entries: entries, byKey: byKey}
}

func lookupBuiltinExact(key CanonicalKey) (*catalogEntry, bool) {
	if key.IsZero() {
		return nil, false
	}
	e, ok := builtin.byKey[key.String()]
	return e, ok
}

func lookupBuiltin(key CanonicalKey) (entry *catalogEntry, exact bool, ok bool) {
	if e, found := lookupBuiltinExact(key); found {
		return e, true, true
	}
	if base, dated := splitDatedSnapshot(key.Model); dated {
		if e, found := lookupBuiltinExact(CanonicalKey{Provider: key.Provider, Model: base}); found {
			return e, false, true
		}
	}
	return nil, false, false
}

func applyChannelSpecials(caps ModelCapabilities, entry *catalogEntry, opts LookupOptions, exact bool) ModelCapabilities {
	if !exact {
		// Dated snapshots never inherit sensitive audio or speed-tier claims.
		caps.SupportsAudio = false
		caps.AudioInputKnown = true
		caps.SpeedModes = nil
		return caps
	}
	if entry == nil || !opts.AllowChannelSpecials {
		caps.SpeedModes = nil
		return caps
	}
	channel := strings.ToLower(strings.TrimSpace(opts.Channel))
	override, ok := entry.ChannelOverrides[channel]
	if !ok {
		caps.SpeedModes = nil
		return caps
	}
	if override.ReasoningMode != "" {
		caps.ReasoningMode = override.ReasoningMode
		caps.SupportsReasoning = NormalizeReasoningMode(override.ReasoningMode) != ReasoningModeNone
	}
	if len(override.ReasoningEfforts) > 0 {
		caps.SupportsReasoning = true
		if caps.ReasoningMode == "" || caps.ReasoningMode == ReasoningModeNone {
			caps.ReasoningMode = ReasoningModeEffort
		}
		caps.ReasoningEfforts = append([]string(nil), override.ReasoningEfforts...)
	}
	if override.DefaultReasoningEffort != "" {
		caps.DefaultReasoningEffort = override.DefaultReasoningEffort
	}
	if len(override.SpeedModes) > 0 {
		caps.SpeedModes = append([]SpeedMode(nil), override.SpeedModes...)
	} else {
		caps.SpeedModes = nil
	}
	normalizeModelCapabilitiesReasoning(&caps)
	return caps
}

func mergeRemoteAndBuiltin(remote ModelCapabilities, builtinEntry *catalogEntry) ModelCapabilities {
	if builtinEntry == nil {
		return CloneCapabilities(remote)
	}
	merged := CloneCapabilities(remote)
	// Preserve remote models.dev facts first; fill only fields omitted by
	// models.dev from the lightweight built-in entry.
	if merged.ContextWindowTokens <= 0 {
		merged.ContextWindowTokens = builtinEntry.ContextWindowTokens
	}
	if merged.MaxInputTokens <= 0 && builtinEntry.MaxInputTokens > 0 && merged.ContextWindowTokens == builtinEntry.ContextWindowTokens {
		merged.MaxInputTokens = builtinEntry.MaxInputTokens
	}
	if merged.MaxOutputTokens <= 0 {
		merged.MaxOutputTokens = builtinEntry.MaxOutputTokens
	}
	if merged.DefaultMaxOutputTokens <= 0 && builtinEntry.DefaultMaxOutputTokens > 0 {
		merged.DefaultMaxOutputTokens = builtinEntry.DefaultMaxOutputTokens
		if merged.MaxOutputTokens > 0 && merged.DefaultMaxOutputTokens > merged.MaxOutputTokens {
			merged.DefaultMaxOutputTokens = merged.MaxOutputTokens
		}
	}
	if !merged.ImageInputKnown && builtinEntry.ImageInputKnown {
		merged.SupportsImages = builtinEntry.SupportsImages
		merged.ImageInputKnown = true
	}
	if !merged.AudioInputKnown && builtinEntry.AudioInputKnown {
		merged.SupportsAudio = builtinEntry.SupportsAudio
		merged.AudioInputKnown = true
	}
	if merged.SupportsReasoning && builtinEntry.DefaultReasoningEffort != "" {
		if SupportsReasoningEffortList(merged.ReasoningEfforts, builtinEntry.DefaultReasoningEffort) {
			merged.DefaultReasoningEffort = builtinEntry.DefaultReasoningEffort
		}
	}
	normalizeModelCapabilitiesReasoning(&merged)
	return merged
}

// defaultOfflineStore provides pure read-only access to the lightweight
// built-in catalog when no runtime Store is supplied.
var defaultOfflineStore = NewStore(StoreOptions{DisableRemote: true})

// LookupModelCapabilities resolves capabilities for one channel/model using
// the offline lightweight built-in catalog without network I/O. Official
// single-vendor channels receive their channel specials; proxy/custom channels
// share canonical model entries without inheriting official channel specials.
func LookupModelCapabilities(provider, name string) (ModelCapabilities, bool) {
	channel := strings.ToLower(strings.TrimSpace(provider))
	return defaultOfflineStore.Lookup(name, LookupOptions{
		Channel:              channel,
		AllowChannelSpecials: channel == "chatgpt" || channel == "openai",
	})
}

// ListRecommendedModels returns one onboarding channel's lightweight built-in
// recommended models in file order.
func ListRecommendedModels(channel string) []string {
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "grok" {
		channel = "xai"
	}
	if channel == "mimo" || channel == "xiaomi-token-plan-cn" {
		channel = "xiaomi"
	}
	var models []string
	for _, e := range builtin.entries {
		if slices.Contains(e.RecommendedChannels, channel) {
			models = append(models, e.Model)
		}
	}
	return models
}

// ReasoningLevelsForModel returns the maintained model's selectable controls
// from the offline built-in catalog.
func ReasoningLevelsForModel(provider, name string) []string {
	caps, ok := LookupModelCapabilities(provider, name)
	if !ok {
		return nil
	}
	return reasoningLevelsFromCapabilities(caps)
}

// ReasoningModeForModel returns none when the catalog declares no controls.
func ReasoningModeForModel(provider, name string) string {
	caps, _ := LookupModelCapabilities(provider, name)
	return caps.ReasoningMode
}

// DefaultReasoningEffortForModel returns the catalog's default effort.
func DefaultReasoningEffortForModel(provider, name string) string {
	caps, _ := LookupModelCapabilities(provider, name)
	return caps.DefaultReasoningEffort
}

// SpeedModesForModel returns a detached copy of declared request-speed modes.
func SpeedModesForModel(provider, name string) []SpeedMode {
	caps, _ := LookupModelCapabilities(provider, name)
	return caps.SpeedModes
}
