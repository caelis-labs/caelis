package modelcatalog

import (
	"strings"
	"time"
)

// CanonicalKey identifies one provider-agnostic catalog entry using canonical
// vendor/model notation (for example "openai/gpt-6.3-astra").
type CanonicalKey struct {
	Provider string
	Model    string
}

// String returns "provider/model", or "" when incomplete.
func (k CanonicalKey) String() string {
	if k.Provider == "" || k.Model == "" {
		return ""
	}
	return k.Provider + "/" + k.Model
}

// IsZero reports whether the canonical key is unset.
func (k CanonicalKey) IsZero() bool {
	return k.Provider == "" || k.Model == ""
}

// LookupOptions carries the connection's actual channel context so canonical
// lookup can apply only trusted mappings and channel-specific specials while
// keeping routing and upstream model IDs untouched.
type LookupOptions struct {
	// Channel is the connection's provider/channel identifier (for example
	// "chatgpt", "openai", "magpie", "custom", or a hidden proxy name).
	Channel string
	// API is the wire protocol dialect (for example "chatgpt", "openai",
	// "openai_responses", "openai_compatible", "anthropic_compatible", "ollama").
	API string
	// AllowChannelSpecials enables channel-specific specials (such as ChatGPT
	// reasoning levels or official OpenAI/ChatGPT Fast speed modes). Callers
	// must set this only when the actual endpoint matches the verified official
	// channel and base URL.
	AllowChannelSpecials bool
}

// trustedCanonicalProviders lists vendor namespaces whose canonical model IDs
// are indexed from models.dev and trusted for cross-channel exact lookup.
// Arbitrary proxy route groups (such as "auto", "group", "vendor", "acme")
// are intentionally excluded.
var trustedCanonicalProviders = map[string]struct{}{
	"openai":     {},
	"anthropic":  {},
	"google":     {},
	"xai":        {},
	"deepseek":   {},
	"xiaomi":     {},
	"minimax":    {},
	"volcengine": {},
	"moonshotai": {},
	"zhipuai":    {},
	"zai":        {},
	"alibaba":    {},
	"mistral":    {},
	"cohere":     {},
}

// IsTrustedCanonicalProvider reports whether provider is a canonical vendor
// namespace indexed by the shared catalog.
func IsTrustedCanonicalProvider(provider string) bool {
	_, ok := trustedCanonicalProviders[strings.ToLower(strings.TrimSpace(provider))]
	return ok
}

// sharedVendorAlias maps vendor identifiers and maintained vendor-specific plan
// aliases shared by both direct vendor connections and proxy/gateway prefixes.
func sharedVendorAlias(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openai":
		return "openai", true
	case "xai", "grok":
		return "xai", true
	case "deepseek":
		return "deepseek", true
	case "xiaomi", "mimo", "xiaomi-token-plan-cn", "xiaomi-token-plan-sgp", "xiaomi-token-plan-ams":
		return "xiaomi", true
	case "anthropic":
		return "anthropic", true
	case "gemini", "google":
		return "google", true
	case "minimax", "minimax-cn", "minimax-coding-plan", "minimax-cn-coding-plan":
		return "minimax", true
	case "volcengine", "volcengine-coding-plan":
		return "volcengine", true
	default:
		return "", false
	}
}

// directChannelVendor admits only active direct single-vendor connection
// channels into their canonical vendor namespace. Retired direct channels
// ("codex", "openai-codex") are intentionally excluded.
func directChannelVendor(channel string) (string, bool) {
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "chatgpt" {
		return "openai", true
	}
	return sharedVendorAlias(channel)
}

// canonicalVendorPrefix maps explicit "<prefix>/<model>" route prefixes on
// proxy, gateway, custom, or hidden channels to a canonical vendor namespace.
// Proxy routes may additionally carry gateway-owned prefixes such as "codex/"
// or multi-vendor aggregator namespaces without reviving direct codex channels.
func canonicalVendorPrefix(prefix string) (string, bool) {
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if vendor, ok := sharedVendorAlias(prefix); ok {
		return vendor, true
	}
	switch prefix {
	case "chatgpt", "codex":
		return "openai", true
	case "moonshotai", "moonshotai-cn":
		return "moonshotai", true
	case "zhipuai", "zhipuai-coding-plan":
		return "zhipuai", true
	case "zai", "zai-coding-plan":
		return "zai", true
	case "alibaba", "alibaba-cn", "alibaba-coding-plan", "alibaba-coding-plan-cn", "alibaba-token-plan", "alibaba-token-plan-cn":
		return "alibaba", true
	default:
		if IsTrustedCanonicalProvider(prefix) {
			return prefix, true
		}
		return "", false
	}
}

// ResolveCanonicalKey maps one connection's channel, API dialect, and upstream
// model ID to a trusted canonical catalog key without rewriting the caller's
// upstream model ID.
//
// Rules:
//   - Local Ollama, retired direct codex/openai-codex channels, and typed
//     judgment APIs never map to the shared chat catalog.
//   - Direct single-vendor channels (including ChatGPT login -> openai) map
//     their bare model IDs (or matching direct-vendor-prefixed IDs) into that
//     vendor.
//   - Proxy, gateway, custom, and hidden channels map explicit trusted
//     "<vendor>/<model>" prefixes (including "openai/", "chatgpt/", "codex/")
//     and unambiguous bare canonical model families (such as "gpt-*", "o3*",
//     "claude-*", "gemini-*", "grok-*", "deepseek-*", "mimo-*") compatible with
//     the wire protocol. Unknown prefixes ("auto/", "group/", "vendor/", "acme/")
//     never map.
//   - Actual catalog hits remain exact-only (plus strictly validated
//     "-YYYY-MM-DD" dated snapshots with sensitive capabilities stripped).
func ResolveCanonicalKey(channel, api, modelID string) (CanonicalKey, bool) {
	channel = strings.ToLower(strings.TrimSpace(channel))
	api = strings.ToLower(strings.TrimSpace(api))
	name := strings.ToLower(strings.TrimSpace(modelID))
	if name == "" {
		return CanonicalKey{}, false
	}
	// Local Ollama runtimes, retired direct codex channels, and typed judgment
	// protocols never map into the shared chat catalog.
	if channel == "ollama" || channel == "codex" || channel == "openai-codex" ||
		api == "ollama" || api == "typesafe-system-one" || api == "openai-decisions" {
		return CanonicalKey{}, false
	}

	if vendor, direct := directChannelVendor(channel); direct {
		if prefix, rest, hasSlash := strings.Cut(name, "/"); hasSlash {
			if rest == "" || strings.Contains(rest, "/") {
				return CanonicalKey{}, false
			}
			mapped, ok := directChannelVendor(prefix)
			if !ok || mapped != vendor {
				return CanonicalKey{}, false
			}
			return CanonicalKey{Provider: vendor, Model: rest}, true
		}
		return CanonicalKey{Provider: vendor, Model: name}, true
	}

	// Proxy, gateway, custom, or hidden channel.
	if prefix, rest, hasSlash := strings.Cut(name, "/"); hasSlash {
		if rest == "" || strings.Contains(rest, "/") {
			return CanonicalKey{}, false
		}
		vendor, ok := canonicalVendorPrefix(prefix)
		if !ok {
			return CanonicalKey{}, false
		}
		return CanonicalKey{Provider: vendor, Model: rest}, true
	}

	vendor, ok := inferUnambiguousBareVendor(name, api)
	if !ok {
		return CanonicalKey{}, false
	}
	return CanonicalKey{Provider: vendor, Model: name}, true
}

func inferUnambiguousBareVendor(modelName, api string) (string, bool) {
	isAnthropicOnly := api == "anthropic" || api == "anthropic_compatible"
	switch {
	case strings.HasPrefix(modelName, "gpt-"),
		strings.HasPrefix(modelName, "chatgpt-"),
		modelName == "o1", strings.HasPrefix(modelName, "o1-"),
		modelName == "o3", strings.HasPrefix(modelName, "o3-"),
		modelName == "o4", strings.HasPrefix(modelName, "o4-"):
		if isAnthropicOnly {
			return "", false
		}
		return "openai", true
	case strings.HasPrefix(modelName, "claude-"):
		return "anthropic", true
	case strings.HasPrefix(modelName, "gemini-"):
		if isAnthropicOnly {
			return "", false
		}
		return "google", true
	case strings.HasPrefix(modelName, "grok-"):
		if isAnthropicOnly {
			return "", false
		}
		return "xai", true
	case strings.HasPrefix(modelName, "deepseek-"):
		return "deepseek", true
	case strings.HasPrefix(modelName, "mimo-"):
		return "xiaomi", true
	case strings.HasPrefix(modelName, "minimax-"):
		return "minimax", true
	case strings.HasPrefix(modelName, "kimi-"):
		return "moonshotai", true
	case strings.HasPrefix(modelName, "glm-"):
		return "zhipuai", true
	case strings.HasPrefix(modelName, "qwen"):
		return "alibaba", true
	default:
		return "", false
	}
}

// splitDatedSnapshot strips a trailing "-YYYY-MM-DD" date suffix when valid.
// Non-date suffixes (for example "-mini", "-preview", "-variant") never match.
func splitDatedSnapshot(modelName string) (base string, ok bool) {
	const suffixLen = len("-2006-01-02")
	if len(modelName) <= suffixLen {
		return "", false
	}
	suffix := modelName[len(modelName)-suffixLen:]
	if suffix[0] != '-' {
		return "", false
	}
	if _, err := time.Parse("-2006-01-02", suffix); err != nil {
		return "", false
	}
	return modelName[:len(modelName)-suffixLen], true
}
