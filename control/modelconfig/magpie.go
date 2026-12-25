package modelconfig

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

const magpieLuna = "openai/gpt-6-luna"

// MagpieLunaDecisions is a menu selection only. Both protocols use the
// canonical upstream ID and retain distinct endpoint and profile identities.
const MagpieLunaDecisions = magpieLuna + ":decisions"

// Magpie is a connection/discovery preset. Upstream IDs remain opaque.
func selectableMagpieModels(ctx context.Context, template ProviderTemplate, baseURL string, client *http.Client, token string, includeJudgments bool, clientVersion string) ([]SelectableModel, error) {
	headers := map[string]string{}
	judgmentOnly := template.API == APISystemOne
	if judgmentOnly || includeJudgments {
		headers["X-Magpie-Deciders"] = "1"
	}
	auth := providers.AuthConfig{Type: model.AuthNone}
	if token != "" {
		auth = providers.AuthConfig{Type: model.AuthAPIKey, Token: token}
	}
	remote, err := providers.DiscoverModels(ctx, providers.Config{
		Provider: "magpie", API: model.APIOpenAIResponses, BaseURL: baseURL,
		HTTPClient: client, Auth: auth, Headers: headers, UserAgent: providerUserAgent(clientVersion),
	})
	if err != nil {
		return nil, fmt.Errorf("modelconfig: discover Magpie models: %w", err)
	}
	out := make([]SelectableModel, 0, len(remote))
	lunaDecisions := SelectableModel{
		Name: MagpieLunaDecisions, Judgment: true,
		Detail:           "GPT-6 Luna Decisions · requires a gateway Decisions route",
		MetadataComplete: true, ImageInputKnown: true, Defaults: judgmentDefaults(),
	}
	for _, entry := range remote {
		kind := strings.ToLower(strings.TrimSpace(entry.Kind))
		if kind == "" || kind == "model" {
			kind = knownMagpieModelKind(entry.Name)
		}
		if kind != "" && kind != "model" && kind != "chat" && kind != "decision" {
			continue
		}
		// Magpie 0.3.5 lists this dual-use ID once, without its optional
		// Decisions route. Never infer it for a group, Codex or other aliases.
		// The selector is reserved so a remote entry cannot impersonate it.
		if strings.EqualFold(entry.Name, MagpieLunaDecisions) {
			continue
		}
		offerLuna := entry.Name == magpieLuna && (judgmentOnly || includeJudgments)
		if offerLuna && (judgmentOnly || kind == "decision") {
			out = append(out, lunaDecisions)
			continue
		}
		judgment := kind == "decision"
		if judgmentOnly && !judgment || !judgmentOnly && judgment && !includeJudgments {
			continue
		}
		defaults := ModelDefaults{ContextWindowTokens: entry.ContextWindowTokens, ImageInput: entry.ImageInput, AudioInput: entry.AudioInput, ReasoningMode: modelcatalog.ReasoningModeNone}
		if defaults.ContextWindowTokens <= 0 {
			defaults.ContextWindowTokens = template.DefaultContextWindowTokens
		}
		if judgment {
			defaults = judgmentDefaults()
		} else {
			defaults.ReasoningLevels = NormalizeReasoningLevels(entry.ReasoningLevels)
			if len(defaults.ReasoningLevels) > 0 {
				defaults.ReasoningMode = modelcatalog.ReasoningModeEffort
				defaults.DefaultReasoningEffort = modelcatalog.PreferredReasoningEffort(defaults.ReasoningLevels)
			}
			reasoning := entry.Reasoning != nil && *entry.Reasoning
			defaults.MaxOutputTokens = modelcatalog.RecommendedFallbackMaxOutputTokens(entry.ContextWindowTokens, entry.MaxOutputTokens, reasoning)
		}
		detail := "Magpie gateway"
		if judgment {
			detail += " · typed judgments"
		} else if len(defaults.ReasoningLevels) > 0 {
			detail += " · reasoning"
		}
		out = append(out, SelectableModel{Name: entry.Name, Judgment: judgment, Detail: detail, MetadataComplete: judgment || entry.ContextWindowTokens > 0 && entry.MaxOutputTokens > 0 && entry.Reasoning != nil, ImageInputKnown: defaults.ImageInput != nil, Defaults: defaults})
		if offerLuna {
			out = append(out, lunaDecisions)
		}
	}
	return uniqueSelectableModels(out), nil
}

// The gateway currently omits kind for this speech recognition model while
// advertising generic chat routes. Xiaomi documents it as audio transcription;
// keep this exact capability fact until discovery exposes a usable kind.
func knownMagpieModelKind(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "xiaomi/mimo-v2.5-asr":
		return "audio_transcription"
	default:
		return ""
	}
}

// JudgmentProvider selects the existing judgment protocol of a gateway or
// custom connection, while retaining the canonical provider identity.
func JudgmentProvider(provider string) string {
	switch provider {
	case "magpie":
		return "magpie-judgment"
	case "custom":
		return "custom-judgment"
	}
	return provider
}

// IsJudgmentProvider reports the configured protocol of an onboarding choice.
func IsJudgmentProvider(provider string) bool {
	template, ok := LookupProvider(provider)
	return ok && judgmentAPI(template.API)
}
