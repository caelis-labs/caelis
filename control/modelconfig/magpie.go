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

// Magpie is a connection/discovery preset. Upstream IDs remain untouched on the
// wire, while omitted metadata can fill from canonical catalog keys via trusted
// exact mapping (still constrained by Magpie's connection declarations and the
// #480 audio boundary).
func selectableMagpieModels(ctx context.Context, catalog *modelcatalog.Store, template ProviderTemplate, baseURL string, client *http.Client, token string, includeJudgments bool, clientVersion string) ([]SelectableModel, error) {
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
	chatNames := make([]string, 0, len(remote))
	for _, entry := range remote {
		kind := strings.ToLower(strings.TrimSpace(entry.Kind))
		if kind == "" || kind == "model" {
			kind = knownMagpieModelKind(entry.Name)
		}
		if kind == "" || kind == "model" || kind == "chat" {
			chatNames = append(chatNames, entry.Name)
		}
	}
	if !judgmentOnly && len(chatNames) > 0 {
		ensureCatalogForConnect(ctx, catalog, "magpie", model.APIOpenAIResponses, baseURL, chatNames...)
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
		var (
			defaults     ModelDefaults
			catalogKnown bool
		)
		if judgment {
			defaults = judgmentDefaults()
		} else {
			declared := connectionCapabilityDeclaration{
				ContextWindowTokens: entry.ContextWindowTokens,
				MaxInputTokens:      entry.MaxInputTokens,
				MaxOutputTokens:     entry.MaxOutputTokens,
				ImageInput:          entry.ImageInput,
				AudioInput:          entry.AudioInput,
				Reasoning:           entry.Reasoning,
			}
			if len(entry.ReasoningLevels) > 0 {
				declared.ReasoningLevels = entry.ReasoningLevels
			}
			defaults, catalogKnown = resolveModelDefaults(catalog, "magpie", model.APIOpenAIResponses, baseURL, entry.Name, declared)
		}
		detail := "Magpie gateway"
		if judgment {
			detail += " · typed judgments"
		} else if len(defaults.ReasoningLevels) > 0 {
			detail += " · reasoning"
		}
		metadataComplete := judgment || (defaults.ContextWindowTokens > 0 && (defaults.MaxOutputLimit > 0 || entry.MaxOutputTokens > 0) && (entry.Reasoning != nil || catalogKnown))
		out = append(out, SelectableModel{
			Name:             entry.Name,
			Judgment:         judgment,
			Detail:           detail,
			MetadataComplete: metadataComplete,
			ImageInputKnown:  defaults.ImageInput != nil,
			Defaults:         defaults,
		})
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
