package modelcatalog

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestCompareReasoningEffortUsesCanonicalOrder(t *testing.T) {
	ordered := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent", "provider-specific"}
	for i := 1; i < len(ordered); i++ {
		if got := CompareReasoningEffort(ordered[i-1], ordered[i]); got >= 0 {
			t.Fatalf("CompareReasoningEffort(%q, %q) = %d, want less than zero", ordered[i-1], ordered[i], got)
		}
	}
	if got := CompareReasoningEffort("very-high", "xhigh"); got != 0 {
		t.Fatalf("CompareReasoningEffort(very-high, xhigh) = %d, want zero", got)
	}
}

func TestPreferredReasoningEffort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		levels []string
		want   string
	}{
		{name: "reasoning beats none", levels: []string{"none", "high"}, want: "high"},
		{name: "medium is preferred", levels: []string{"xhigh", "none", "low", "medium", "high"}, want: "medium"},
		{name: "lower middle without medium", levels: []string{"max", "low", "high", "xhigh"}, want: "high"},
		{name: "none only", levels: []string{"none"}, want: "none"},
		{name: "empty", levels: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := PreferredReasoningEffort(tt.levels); got != tt.want {
				t.Fatalf("PreferredReasoningEffort(%#v) = %q, want %q", tt.levels, got, tt.want)
			}
		})
	}
}

func TestReasoningLevelsFromCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps ModelCapabilities
		want []string
	}{
		{name: "none", caps: ModelCapabilities{ReasoningMode: ReasoningModeNone}},
		{name: "toggle", caps: ModelCapabilities{SupportsReasoning: true, ReasoningMode: ReasoningModeToggle}, want: []string{"none", "high"}},
		{name: "toggle with efforts", caps: ModelCapabilities{SupportsReasoning: true, ReasoningMode: ReasoningModeToggle, ReasoningEfforts: []string{"low", "max"}}, want: []string{"none", "low", "max"}},
		{name: "effort", caps: ModelCapabilities{SupportsReasoning: true, ReasoningMode: ReasoningModeEffort, ReasoningEfforts: []string{"low", "xhigh"}}, want: []string{"low", "xhigh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reasoningLevelsFromCapabilities(tc.caps); !sameStrings(got, tc.want) {
				t.Fatalf("reasoning levels = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCoreCatalogIsOneValidatedSource(t *testing.T) {
	var entries []catalogEntry
	if err := json.Unmarshal(catalogJSON, &entries); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		key := e.Provider + "/" + e.Model
		if seen[key] || e.Model == "" || e.ContextWindowTokens <= 0 || (e.DefaultMaxOutputTokens <= 0 && e.MaxOutputTokens <= 0) || !e.SupportsToolCalls {
			t.Fatalf("invalid catalog entry: %s", key)
		}
		seen[key] = true
		switch e.Provider {
		case "openai", "xai", "deepseek", "xiaomi":
		default:
			t.Fatalf("non-canonical builtin provider %s (must not duplicate channel keys)", e.Provider)
		}
		caps, ok := LookupModelCapabilities(e.Provider, e.Model)
		if !ok || caps.ContextWindowTokens != e.ContextWindowTokens {
			t.Fatalf("lookup differs from directory: %s", key)
		}
		if e.DefaultReasoningEffort != "" && !slices.Contains(e.ReasoningEfforts, e.DefaultReasoningEffort) {
			t.Fatalf("unsupported default effort: %s", key)
		}
	}

	// Verify Astra limits (1,050,000 context / 922,000 input / 128,000 output)
	// and shared openai/gpt-xxx canonical keys across ChatGPT and proxy channels.
	astra, ok := LookupModelCapabilities("openai", "gpt-6.3-astra")
	if !ok || astra.ContextWindowTokens != 1050000 || astra.MaxInputTokens != 922000 || astra.MaxOutputTokens != 128000 || !astra.SupportsImages || !astra.SupportsAudio {
		t.Fatalf("openai/gpt-6.3-astra = %+v, ok=%t", astra, ok)
	}
	if got := ReasoningLevelsForModel("openai", "gpt-6.3-astra"); !slices.Equal(got, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("openai/gpt-6.3-astra reasoning = %v, want standard levels without ChatGPT specials", got)
	}
	chatGPTAstra, ok := LookupModelCapabilities("chatgpt", "gpt-6.3-astra")
	if !ok || chatGPTAstra.ContextWindowTokens != 1050000 || chatGPTAstra.MaxInputTokens != 922000 || chatGPTAstra.MaxOutputTokens != 128000 {
		t.Fatalf("chatgpt/gpt-6.3-astra = %+v, ok=%t", chatGPTAstra, ok)
	}
	if got := ReasoningLevelsForModel("chatgpt", "gpt-6.3-astra"); !slices.Equal(got, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}) {
		t.Fatalf("chatgpt/gpt-6.3-astra reasoning = %v, want ChatGPT specials preserved", got)
	}
	if len(SpeedModesForModel("chatgpt", "gpt-6.3-astra")) != 1 || len(SpeedModesForModel("openai", "gpt-6.3-astra")) != 1 {
		t.Fatal("official chatgpt/openai Fast speed mode missing for gpt-6.3-astra")
	}

	recommended := ListRecommendedModels("chatgpt")
	if len(recommended) != 8 || !slices.Contains(recommended, "gpt-6.3-astra") || !slices.Contains(recommended, "gpt-6.2-sol") {
		t.Fatalf("ChatGPT recommendations = %v", recommended)
	}
	for _, provider := range []string{"openai", "openrouter", "anthropic", "magpie", "custom"} {
		if len(ListRecommendedModels(provider)) != 0 {
			t.Fatalf("unexpected maintained recommendations for %s", provider)
		}
	}
}

func TestCanonicalKeyMappingAndNoPrefixInheritance(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		channel string
		api     string
		model   string
		wantKey string
		wantHit bool
	}{
		{"chatgpt bare", "chatgpt", "chatgpt", "gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"openai bare", "openai", "openai", "gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"openai same-vendor prefix", "openai", "openai", "openai/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"openai rejects codex prefix", "openai", "openai", "codex/gpt-6.3-astra", "", false},
		{"retired codex direct bare rejected", "codex", "openai_responses", "gpt-6.3-astra", "", false},
		{"retired codex direct prefixed rejected", "codex", "openai_responses", "codex/gpt-6.3-astra", "", false},
		{"retired openai-codex direct bare rejected", "openai-codex", "openai_responses", "gpt-6.3-astra", "", false},
		{"retired openai-codex direct prefixed rejected", "openai-codex", "openai_responses", "openai/gpt-6.3-astra", "", false},
		{"grok direct alias", "grok", "xai_responses", "grok-4.7", "xai/grok-4.7", true},
		{"mimo direct alias", "mimo", "mimo", "mimo-v2.6-pro", "xiaomi/mimo-v2.6-pro", true},
		{"xiaomi token plan direct alias", "xiaomi-token-plan-cn", "mimo", "mimo-v2.6-pro", "xiaomi/mimo-v2.6-pro", true},
		{"gemini direct alias", "gemini", "gemini", "gemini-2.5-pro", "google/gemini-2.5-pro", false},
		{"minimax-cn direct alias", "minimax-cn", "minimax", "MiniMax-M2", "minimax/minimax-m2", false},
		{"volcengine-coding-plan direct alias", "volcengine-coding-plan", "volcengine_coding", "doubao-seed", "volcengine/doubao-seed", false},
		{"magpie openai prefix", "magpie", "openai_responses", "openai/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"magpie codex prefix", "magpie", "openai_responses", "codex/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"magpie chatgpt prefix", "magpie", "openai_responses", "chatgpt/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"proxy moonshotai-cn alias prefix", "openrouter", "openrouter", "moonshotai-cn/kimi-k2", "moonshotai/kimi-k2", false},
		{"proxy zhipuai-coding-plan alias prefix", "openrouter", "openrouter", "zhipuai-coding-plan/glm-5", "zhipuai/glm-5", false},
		{"proxy alibaba-cn alias prefix", "openrouter", "openrouter", "alibaba-cn/qwen3-coder", "alibaba/qwen3-coder", false},
		{"custom responses bare", "custom", "openai_responses", "gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"custom responses prefixed", "custom", "openai_responses", "openai/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"hidden proxy bare", "hidden-proxy", "openai_responses", "gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"hidden proxy prefixed", "hidden-proxy", "openai_compatible", "openai/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"openrouter prefixed", "openrouter", "openrouter", "openai/gpt-6.3-astra", "openai/gpt-6.3-astra", true},
		{"untrusted auto prefix", "magpie", "openai_responses", "auto/gpt-6.3-astra", "", false},
		{"untrusted group prefix", "magpie", "openai_responses", "group/gpt-6.3-astra", "", false},
		{"untrusted vendor prefix", "magpie", "openai_responses", "vendor/gpt-6.3-astra", "", false},
		{"untrusted acme prefix", "custom", "openai_responses", "acme/gpt-6.3-astra", "", false},
		{"multi-segment route rejected", "magpie", "openai_responses", "org/openai/gpt-6.3-astra", "", false},
		{"anthropic wire ignores bare gpt", "custom", "anthropic_compatible", "gpt-6.3-astra", "", false},
		{"ollama excluded", "ollama", "ollama", "gpt-6.3-astra", "", false},
		{"judgment excluded", "magpie", "typesafe-system-one", "openai/gpt-6-luna", "", false},
		{"decisions excluded", "magpie", "openai-decisions", "openai/gpt-6-luna", "", false},
		{"unknown variant no hit", "chatgpt", "chatgpt", "gpt-6.3-astra-mini", "openai/gpt-6.3-astra-mini", false},
		{"unknown variant suffix no hit", "xai", "xai_responses", "grok-4.7-preview", "xai/grok-4.7-preview", false},
		{"unknown variant suffix deepseek no hit", "deepseek", "deepseek", "deepseek-flash-custom", "deepseek/deepseek-flash-custom", false},
		{"unknown variant suffix xiaomi no hit", "xiaomi", "mimo", "mimo-v2.6-pro-lite", "xiaomi/mimo-v2.6-pro-lite", false},
		{"openrouter modifier suffix no hit", "openrouter", "openrouter", "openai/gpt-6.3-astra:free", "openai/gpt-6.3-astra:free", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key, mapped := ResolveCanonicalKey(tc.channel, tc.api, tc.model)
			if key.String() != tc.wantKey || mapped != (tc.wantKey != "") {
				t.Fatalf("ResolveCanonicalKey(%q, %q, %q) = %q (%t), want %q", tc.channel, tc.api, tc.model, key.String(), mapped, tc.wantKey)
			}
			caps, ok := defaultOfflineStore.Lookup(tc.model, LookupOptions{Channel: tc.channel, API: tc.api})
			if ok != tc.wantHit {
				t.Fatalf("Lookup(%q) ok = %t, want %t (caps=%+v)", tc.model, ok, tc.wantHit, caps)
			}
			if ok && len(caps.SpeedModes) > 0 {
				t.Fatalf("Lookup without AllowChannelSpecials leaked speed modes: %+v", caps.SpeedModes)
			}
		})
	}

	// Dated snapshot strips sensitive audio and speed-mode capabilities.
	dated, ok := LookupModelCapabilities("chatgpt", "gpt-6.3-astra-2026-12-01")
	if !ok || dated.SupportsAudio || !dated.AudioInputKnown || len(dated.SpeedModes) != 0 {
		t.Fatalf("dated snapshot capabilities = %+v (ok=%t), want audio=false and no speed modes", dated, ok)
	}
}

func TestSuggestedDefaultMaxOutputTokensDistinguishesBudgetAndCeiling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		context   int
		maxInput  int
		maxOutput int
		reasoning bool
		want      int
	}{
		{"astra partitioned 922k+128k=1050k", 1050000, 922000, 128000, true, 128000},
		{"gpt-5.4-mini partitioned 272k+128k=400k", 400000, 272000, 128000, true, 128000},
		{"grok shared window 500k/500k stays bounded", 500000, 0, 500000, true, 32768},
		{"mimo shared window 1m/131k stays bounded", 1048576, 0, 131072, true, 32768},
		{"volcengine overlapping input=context=output stays bounded", 1048576, 1048576, 1048576, true, 32768},
		{"small model ceiling respected", 32000, 0, 4096, false, 4096},
		{"unknown reasoning safe default", 128000, 0, 0, true, 32768},
		{"unknown non-reasoning safe default", 128000, 0, 0, false, 8192},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := SuggestedDefaultMaxOutputTokens(tt.context, tt.maxInput, tt.maxOutput, tt.reasoning); got != tt.want {
				t.Fatalf("SuggestedDefaultMaxOutputTokens(%d, %d, %d, %t) = %d, want %d", tt.context, tt.maxInput, tt.maxOutput, tt.reasoning, got, tt.want)
			}
		})
	}
}

func TestCatalogLookupReturnsDetachedCapabilities(t *testing.T) {
	a, _ := LookupModelCapabilities("chatgpt", "gpt-6.1-sol")
	a.ReasoningEfforts[0] = "invalid"
	b, _ := LookupModelCapabilities("chatgpt", "gpt-6.1-sol")
	if b.ReasoningEfforts[0] == "invalid" {
		t.Fatal("caller changed catalog")
	}
}

func TestDeepSeekCatalogMatchesCurrentCapabilities(t *testing.T) {
	for _, name := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		caps, ok := LookupModelCapabilities("deepseek", name)
		if !ok || !caps.SupportsJSONOutput || caps.ContextWindowTokens != 1048576 || caps.MaxOutputTokens != 393216 {
			t.Fatalf("DeepSeek limits/JSON support for %s = %#v, known=%t", name, caps, ok)
		}
		if got := ReasoningLevelsForModel("deepseek", name); !slices.Equal(got, []string{"none", "low", "high", "max"}) || caps.DefaultReasoningEffort != "high" {
			t.Fatalf("DeepSeek reasoning for %s = %v, default=%q", name, got, caps.DefaultReasoningEffort)
		}
	}
}

func TestRetiredMiMoModelsKeepCapabilitiesWithoutRecommendations(t *testing.T) {
	if got := ListRecommendedModels("xiaomi"); !slices.Equal(got, []string{"mimo-v2.6-flash", "mimo-v2.6-pro"}) {
		t.Fatalf("MiMo recommendations = %v", got)
	}
	for _, name := range []string{"mimo-v2.5", "mimo-v2.5-pro"} {
		if caps, ok := LookupModelCapabilities("xiaomi", name); !ok || !caps.SupportsImages || caps.ContextWindowTokens != 1050000 {
			t.Fatalf("retired MiMo capabilities for %s = %#v, known=%t", name, caps, ok)
		}
	}
}

func sameStrings(a, b []string) bool { return slices.Equal(a, b) }

func TestLowestReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		levels []string
		want   string
	}{
		{nil, ""}, {[]string{"", "  ", "auto", "opaque"}, ""},
		{[]string{"high", "none", "low"}, "none"},
		{[]string{"medium", "LOW", "low", " minimal "}, "minimal"},
		{[]string{"medium", "xhigh", "low"}, "low"},
		{[]string{"ultra", "very-high", "max"}, "xhigh"},
		{[]string{"high", "", "medium"}, "medium"},
	} {
		if got := LowestReasoningEffort(tc.levels); got != tc.want {
			t.Errorf("lowest(%q) = %q, want %q", tc.levels, got, tc.want)
		}
	}
}
