package modelcatalog

import (
	"sort"
	"strings"
)

// SpeedMode describes one non-default request-speed level supported by a model.
type SpeedMode struct {
	Level       string `json:"level"`
	Description string `json:"description"`
}

// ModelCapabilities describes known capabilities and limits for one canonical model.
type ModelCapabilities struct {
	// ContextWindowTokens is the model's total context window (input + output).
	ContextWindowTokens int `json:"context_window"`
	// MaxInputTokens is the hard input token limit when distinct from
	// ContextWindowTokens (for example, 922000 within a 1050000 context window).
	// Zero means no separate input limit below ContextWindowTokens is declared.
	MaxInputTokens int `json:"max_input,omitempty"`
	// MaxOutputTokens is the hard maximum output token ceiling the model supports.
	MaxOutputTokens int `json:"max_output,omitempty"`
	// DefaultMaxOutputTokens is an explicit conservative default output budget
	// when distinct from MaxOutputTokens. Zero lets callers derive a budget via
	// SuggestedDefaultMaxOutputTokens.
	DefaultMaxOutputTokens int `json:"default_max_output,omitempty"`
	// SupportsImages indicates whether the model accepts image inputs.
	SupportsImages bool `json:"images"`
	// ImageInputKnown distinguishes an explicit image-modality declaration
	// (true or false) from omitted modality metadata.
	ImageInputKnown bool `json:"images_known,omitempty"`
	// SupportsAudio indicates whether the model accepts inline audio inputs.
	SupportsAudio bool `json:"audio"`
	// AudioInputKnown distinguishes an explicit audio-modality declaration
	// (true or false) from omitted modality metadata.
	AudioInputKnown bool `json:"audio_known,omitempty"`
	// SupportsToolCalls indicates whether the model supports function/tool calling.
	SupportsToolCalls bool `json:"tool_calls"`
	// SupportsReasoning indicates whether the model supports thinking/reasoning mode.
	SupportsReasoning bool `json:"reasoning"`
	// ReasoningMode describes how reasoning is controlled: none|toggle|effort|fixed.
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	// ReasoningEfforts lists supported reasoning effort levels (for example:
	// low|medium|high|xhigh). Empty means toggle-only or no declared effort list.
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	// DefaultReasoningEffort is the recommended default effort when the model
	// uses effort-based reasoning.
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// SpeedModes lists non-default request-speed levels and their user-facing
	// tradeoffs. Channel gating restricts these to verified official endpoints.
	SpeedModes []SpeedMode `json:"speed_modes,omitempty"`
	// SupportsJSONOutput indicates whether the model supports structured JSON output.
	SupportsJSONOutput bool `json:"json_output"`
}

const (
	ReasoningModeNone   = "none"
	ReasoningModeToggle = "toggle"
	ReasoningModeEffort = "effort"
	ReasoningModeFixed  = "fixed"
)

// DefaultModelCapabilities returns conservative safe defaults for unknown models.
func DefaultModelCapabilities() ModelCapabilities {
	return ModelCapabilities{
		ContextWindowTokens:    128000,
		MaxOutputTokens:        0,
		DefaultMaxOutputTokens: conservativeDefaultMaxOutputTokens(128000, false),
		SupportsToolCalls:      true,
		ReasoningMode:          ReasoningModeNone,
		SupportsJSONOutput:     true,
	}
}

func conservativeDefaultMaxOutputTokens(contextWindow int, reasoning bool) int {
	defaultTokens := 8192
	if reasoning {
		defaultTokens = 32768
	}
	return capSuggestedDefaultMaxOutput(contextWindow, defaultTokens, reasoning)
}

func capSuggestedDefaultMaxOutput(contextWindow int, suggested int, reasoning bool) int {
	if suggested <= 0 {
		return suggested
	}
	if contextWindow <= 0 {
		return suggested
	}
	if !reasoning {
		contextCap := contextWindow / 8
		if contextCap > 0 && contextCap < suggested {
			return contextCap
		}
	}
	if suggested >= contextWindow {
		return max(1, contextWindow/4)
	}
	return suggested
}

// SuggestedDefaultMaxOutputTokens selects a default per-request output budget
// distinct from a model's hard output ceiling:
//   - When the model partitions input and output within contextWindow
//     (maxInput > 0 && maxInput + maxOutput <= contextWindow, such as GPT-6.3
//     Astra 922000 + 128000 = 1050000), the dedicated maxOutput does not reduce
//     the input window and is used directly without forcing a 32k cap.
//   - When maxOutput shares the context window (no separate partitioned input
//     ceiling, such as Grok 4.7 500k/500k or MiMo 1M/131k), a conservative
//     default budget bounded by maxOutput and contextWindow is selected while
//     preserving maxOutput as the separate hard ceiling.
//   - When maxOutput is unknown (<= 0), conservative safe defaults apply.
func SuggestedDefaultMaxOutputTokens(contextWindow, maxInput, maxOutput int, reasoning bool) int {
	if maxOutput <= 0 {
		return conservativeDefaultMaxOutputTokens(contextWindow, reasoning)
	}
	if maxInput > 0 && contextWindow > 0 && maxInput+maxOutput <= contextWindow {
		return maxOutput
	}
	if maxOutput <= 4096 && (contextWindow <= 0 || maxOutput <= contextWindow/4) {
		return maxOutput
	}
	conservative := conservativeDefaultMaxOutputTokens(contextWindow, reasoning)
	if maxOutput < conservative {
		return maxOutput
	}
	return conservative
}

// CloneCapabilities returns a detached copy of caps so callers cannot mutate
// catalog-owned slices.
func CloneCapabilities(caps ModelCapabilities) ModelCapabilities {
	caps.ReasoningEfforts = append([]string(nil), caps.ReasoningEfforts...)
	caps.SpeedModes = append([]SpeedMode(nil), caps.SpeedModes...)
	return caps
}

// NormalizeReasoningEffort canonicalizes one reasoning effort value.
// Known aliases:
//
//	very_high, very-high, veryhigh -> xhigh
func NormalizeReasoningEffort(input string) string {
	value := strings.ToLower(strings.TrimSpace(input))
	value = strings.ReplaceAll(value, "-", "_")
	value = strings.ReplaceAll(value, " ", "_")
	switch value {
	case "":
		return ""
	case "very_high", "veryhigh":
		return "xhigh"
	default:
		return value
	}
}

// CompareReasoningEffort compares canonical reasoning efforts from least to
// most intensive. Known efforts sort before unknown provider-specific values;
// unknown values use their normalized lexical order for determinism.
func CompareReasoningEffort(left, right string) int {
	left = NormalizeReasoningEffort(left)
	right = NormalizeReasoningEffort(right)
	leftRank, leftKnown := reasoningEffortRank(left)
	rightRank, rightKnown := reasoningEffortRank(right)
	switch {
	case leftKnown && !rightKnown:
		return -1
	case !leftKnown && rightKnown:
		return 1
	case leftKnown && rightKnown && leftRank < rightRank:
		return -1
	case leftKnown && rightKnown && leftRank > rightRank:
		return 1
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

// LowestReasoningEffort returns the least intensive declared level with a
// known rank. Provider-specific labels have no implied intensity.
func LowestReasoningEffort(levels []string) string {
	lowest := ""
	var rank int
	for _, raw := range levels {
		level := NormalizeReasoningEffort(raw)
		if r, ok := reasoningEffortRank(level); ok && (lowest == "" || r < rank) {
			lowest, rank = level, r
		}
	}
	return lowest
}

// AboveMinimumReasoningEffort compares declared intensities only. Unknown
// labels have a stable display order but no known relative cost.
func AboveMinimumReasoningEffort(effort string, levels []string) bool {
	rank, known := reasoningEffortRank(NormalizeReasoningEffort(effort))
	lowest, ranked := reasoningEffortRank(LowestReasoningEffort(levels))
	return known && ranked && rank > lowest
}

// PreferredReasoningEffort selects the canonical default for one supported
// effort set. A reasoning-bearing choice wins over none, and medium wins when
// available. Otherwise it returns the lower middle reasoning-bearing choice
// after sorting by intensity: low/high/xhigh selects high, while
// low/high/xhigh/max also selects high. None is returned only when it is the
// sole supported choice.
func PreferredReasoningEffort(levels []string) string {
	levels = normalizeReasoningEffortList(levels)
	reasoningLevels := make([]string, 0, len(levels))
	hasNone := false
	for _, level := range levels {
		if level == "none" {
			hasNone = true
			continue
		}
		if level == "medium" {
			return level
		}
		reasoningLevels = append(reasoningLevels, level)
	}
	if len(reasoningLevels) == 0 {
		if hasNone {
			return "none"
		}
		return ""
	}
	sort.SliceStable(reasoningLevels, func(i, j int) bool {
		return CompareReasoningEffort(reasoningLevels[i], reasoningLevels[j]) < 0
	})
	return reasoningLevels[(len(reasoningLevels)-1)/2]
}

func reasoningEffortRank(value string) (int, bool) {
	switch value {
	case "none":
		return 0, true
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	case "ultra":
		return 7, true
	case "persistent":
		return 8, true
	default:
		return 0, false
	}
}

func NormalizeReasoningMode(input string) string {
	switch strings.ToLower(strings.TrimSpace(input)) {
	case ReasoningModeNone:
		return ReasoningModeNone
	case ReasoningModeToggle, "boolean", "onoff":
		return ReasoningModeToggle
	case ReasoningModeEffort, "levels":
		return ReasoningModeEffort
	case ReasoningModeFixed, "always_on", "always-on", "fixed_on", "fixed-on":
		return ReasoningModeFixed
	default:
		return ""
	}
}

func normalizeReasoningEffortList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, one := range in {
		normalized := NormalizeReasoningEffort(one)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

func normalizeModelCapabilitiesReasoning(caps *ModelCapabilities) {
	if caps == nil {
		return
	}
	caps.ReasoningEfforts = normalizeReasoningEffortList(caps.ReasoningEfforts)
	caps.DefaultReasoningEffort = NormalizeReasoningEffort(caps.DefaultReasoningEffort)
	mode := NormalizeReasoningMode(caps.ReasoningMode)
	switch {
	case !caps.SupportsReasoning:
		caps.ReasoningMode = ReasoningModeNone
		caps.ReasoningEfforts = nil
		caps.DefaultReasoningEffort = ""
		return
	case mode != "":
		caps.ReasoningMode = mode
	case len(caps.ReasoningEfforts) > 0:
		caps.ReasoningMode = ReasoningModeEffort
	default:
		// A reasoning-capable model without selectable toggle or effort
		// options keeps SupportsReasoning=true (for budget defaults) while
		// leaving ReasoningMode=ReasoningModeNone so callers never fabricate
		// ReasoningModeFixed or synthetic effort selectors.
		caps.ReasoningMode = ReasoningModeNone
		caps.DefaultReasoningEffort = ""
		return
	}
	if caps.ReasoningMode != ReasoningModeEffort && caps.ReasoningMode != ReasoningModeToggle {
		caps.ReasoningEfforts = nil
		caps.DefaultReasoningEffort = ""
		return
	}
	if len(caps.ReasoningEfforts) == 0 {
		caps.DefaultReasoningEffort = ""
		return
	}
	if caps.DefaultReasoningEffort == "" || !SupportsReasoningEffortList(caps.ReasoningEfforts, caps.DefaultReasoningEffort) {
		caps.DefaultReasoningEffort = PreferredReasoningEffort(caps.ReasoningEfforts)
	}
}

func SupportsReasoningEffortList(levels []string, effort string) bool {
	normalized := NormalizeReasoningEffort(effort)
	if normalized == "" {
		return false
	}
	for _, one := range normalizeReasoningEffortList(levels) {
		if one == normalized {
			return true
		}
	}
	return false
}

// ReasoningLevelsFromCapabilities expands a model's reasoning mode and efforts
// into the selectable canonical effort list.
func ReasoningLevelsFromCapabilities(caps ModelCapabilities) []string {
	return reasoningLevelsFromCapabilities(caps)
}

func reasoningLevelsFromCapabilities(caps ModelCapabilities) []string {
	normalizeModelCapabilitiesReasoning(&caps)
	switch caps.ReasoningMode {
	case ReasoningModeEffort:
		return append([]string(nil), caps.ReasoningEfforts...)
	case ReasoningModeToggle:
		if len(caps.ReasoningEfforts) > 0 {
			out := make([]string, 0, len(caps.ReasoningEfforts)+1)
			out = append(out, "none")
			for _, effort := range caps.ReasoningEfforts {
				if effort != "none" {
					out = append(out, effort)
				}
			}
			return out
		}
		return []string{"none", "high"}
	case ReasoningModeFixed:
		return []string{"low", "medium", "high"}
	default:
		return nil
	}
}
