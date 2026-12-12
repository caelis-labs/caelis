package modelconfig

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

func TestAudioInputIsEndpointScoped(t *testing.T) {
	for _, tc := range []struct {
		provider, base, name string
		want                 bool
	}{
		{"openai-codex", CodexOAuthBaseURL, "gpt-6.3-astra", true},
		{"openai-codex", CodexOAuthBaseURL, "gpt-6.2-astra", false},
		{"openai-codex", CodexOAuthBaseURL, "gpt-6.3-astra-unknown", false},
		{"openai-codex", "https://other.invalid/v1", "gpt-6.3-astra", false},
		{"magpie", "http://127.0.0.1:3425/v1", "codex/gpt-6.3-astra", true},
		{"magpie", "http://127.0.0.1:3425/v1", "openai/gpt-6.3-astra", true},
		{"magpie", "http://127.0.0.1:3425/v1", "auto/gpt-6.3-astra", false},
		{"magpie", "https://other.invalid/v1", "codex/gpt-6.3-astra", false},
		{"custom", "https://other.invalid/v1", "gpt-6.3-astra", false},
	} {
		cfg := Config{Provider: tc.provider, BaseURL: tc.base, Model: tc.name, API: model.APIOpenAIResponses}
		if tc.provider == "openai-codex" {
			cfg.API = model.APIOpenAICodex
		}
		if modelSupportsAudio(cfg) != tc.want {
			t.Errorf("unexpected audio capability for %+v", tc)
		}
	}
}
