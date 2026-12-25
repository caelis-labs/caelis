package modelconfig

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

func TestModelAudioInputPreservesUnknownAndAcceptedSnapshot(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for _, tc := range []struct {
		name string
		cfg  Config
		want *bool
	}{
		{"unknown", Config{Provider: "custom", API: model.APIOpenAIResponses, BaseURL: "https://private.invalid/v1", Model: "unlisted-fixture"}, nil},
		{"explicit-yes", Config{Provider: "custom", API: model.APIOpenAIResponses, BaseURL: "https://private.invalid/v1", Model: "unlisted-fixture", AudioInput: &yes}, &yes},
		{"explicit-no", Config{Provider: "custom", API: model.APIOpenAIResponses, BaseURL: "https://private.invalid/v1", Model: "unlisted-fixture", AudioInput: &no}, &no},
		{"saved-wins-over-catalog", Config{Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6.3-astra", AudioInput: &no}, &no},
		{"catalog-exact-match", Config{Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6.3-astra"}, &yes},
		{"catalog-dated-snapshot-does-not-inherit-audio", Config{Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6.3-astra-2026-12-01"}, &no},
		{"catalog-non-audio-model", Config{Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6.2-astra"}, &no},
		{"judgment-model-false", Config{Provider: "magpie", API: APISystemOne, Model: "typesafe/jev-latest"}, &no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ModelAudioInput(tc.cfg)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("ModelAudioInput() = %v, want %v", got, tc.want)
			}
			if got != nil {
				*got = !*got
				if tc.cfg.AudioInput != nil && *tc.cfg.AudioInput != *tc.want {
					t.Fatal("returned alias into model configuration")
				}
			}
		})
	}
}

func TestModelSupportsAudioFollowsDeclarationAcrossProvidersAndTransport(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for _, tc := range []struct {
		name     string
		cfg      Config
		wantExec bool
	}{
		{
			name: "custom responses explicit audio true on arbitrary url and name",
			cfg: Config{
				Provider: "custom", API: model.APIOpenAIResponses, BaseURL: "https://gateway-a.invalid/v1",
				Model: "acme/audio-v1", Token: "fixture", AudioInput: &yes,
			},
			wantExec: true,
		},
		{
			name: "magpie responses explicit audio true on non-default url and arbitrary prefix",
			cfg: Config{
				Provider: "magpie", API: model.APIOpenAIResponses, BaseURL: "https://gateway-b.invalid/v1",
				Model: "auto/gpt-6.3-astra", Token: "fixture", AudioInput: &yes,
			},
			wantExec: true,
		},
		{
			name: "openai responses explicit audio true",
			cfg: Config{
				Provider: "openai", API: model.APIOpenAI, BaseURL: "https://api.openai.com/v1",
				Model: "gpt-6.3-astra", Token: "fixture", AudioInput: &yes,
			},
			wantExec: true,
		},
		{
			name: "openai responses-compatible explicit audio true",
			cfg: Config{
				Provider: "openai-responses-compatible", API: model.APIOpenAIResponses, BaseURL: "https://proxy.invalid/v1",
				Model: "vendor/custom-audio", Token: "fixture", AudioInput: &yes,
			},
			wantExec: true,
		},
		{
			name: "old magpie whitelist without audio declaration is false",
			cfg: Config{
				Provider: "magpie", API: model.APIOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1",
				Model: "codex/gpt-6.3-astra", AuthType: model.AuthNone,
			},
			wantExec: false,
		},
		{
			name: "old magpie openai prefix without audio declaration is false",
			cfg: Config{
				Provider: "magpie", API: model.APIOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1",
				Model: "openai/gpt-6.3-astra", AuthType: model.AuthNone,
			},
			wantExec: false,
		},
		{
			name: "explicit audio false hides audio on responses",
			cfg: Config{
				Provider: "magpie", API: model.APIOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1",
				Model: "codex/gpt-6.3-astra", AuthType: model.AuthNone, AudioInput: &no,
			},
			wantExec: false,
		},
		{
			name: "chatgpt subscription transport rejects audio even when model declares audio",
			cfg: Config{
				Provider: "chatgpt", API: model.APIChatGPT, BaseURL: ChatGPTOAuthBaseURL,
				Model: "gpt-6.3-astra", AuthType: model.AuthOAuthToken, HTTPClient: &http.Client{}, AudioInput: &yes,
			},
			wantExec: false,
		},
		{
			name: "chat completions transport does not advertise audio even when declared",
			cfg: Config{
				Provider: "custom", API: model.APIOpenAICompatible, BaseURL: "https://gateway-c.invalid/v1",
				Model: "acme/audio-v1", Token: "fixture", AudioInput: &yes,
			},
			wantExec: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ModelSupportsAudio(tc.cfg); got != tc.wantExec {
				t.Fatalf("ModelSupportsAudio() = %v, want %v", got, tc.wantExec)
			}
			resolved, err := BuildModel(tc.cfg, ModelBuildOptions{})
			if err != nil {
				t.Fatalf("BuildModel() error = %v", err)
			}
			caps, declared := model.CapabilitiesOf(resolved.Model)
			if !declared {
				t.Fatal("built model did not declare capabilities")
			}
			if caps.AudioInput != tc.wantExec {
				t.Fatalf("built model AudioInput = %v, want %v (metadata=%v)", caps.AudioInput, tc.wantExec, ModelSupportsAudio(tc.cfg))
			}
		})
	}
}

func TestAudioCapabilityDiscoveryAndPersistenceAcrossProviders(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	roundTripPersist := func(t *testing.T, cfg Config) Config {
		t.Helper()
		rawCfg, err := json.Marshal(SanitizePersistedConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		rawEp, err := json.Marshal(SanitizePersistedProviderEndpoint(ProviderEndpointFromConfig(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		var saved Config
		var ep ProviderEndpointConfig
		if err := json.Unmarshal(rawCfg, &saved); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawEp, &ep); err != nil {
			t.Fatal(err)
		}
		rehydrated := MergeConfigProviderEndpoint(saved, ep)
		rehydrated.Token = "fixture"
		return rehydrated
	}

	magpieClient := &http.Client{Transport: modelconfigRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[
			{"id":"vendor/audio-model","context_window":258400,"max_output_tokens":32768,"reasoning":false,"modalities":{"input":["text","image","audio"]}},
			{"id":"codex/gpt-6.3-astra","context_window":258400,"max_output_tokens":32768,"reasoning":false,"modalities":{"input":["text","image"]}}
		]}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	magpieConfigs, err := AssembleConnect(context.Background(), ConnectRequest{
		Provider: "magpie", BaseURL: "https://remote-magpie.invalid/v1", APIKey: "fixture", HTTPClient: magpieClient,
		Models: []ModelSelection{{Name: "vendor/audio-model"}, {Name: "codex/gpt-6.3-astra"}},
	}, ConnectOptions{})
	if err != nil || len(magpieConfigs) != 2 {
		t.Fatalf("magpie AssembleConnect = %#v, %v", magpieConfigs, err)
	}
	customConfigs, err := AssembleConnect(context.Background(), ConnectRequest{
		Provider: "custom-responses", BaseURL: "https://custom-responses.invalid/v1", APIKey: "fixture",
		Models: []ModelSelection{
			{Name: "acme/audio-model", ImageInput: &yes, AudioInput: &yes},
			{Name: "acme/text-image", ImageInput: &yes, AudioInput: &no},
		},
	}, ConnectOptions{})
	if err != nil || len(customConfigs) != 2 {
		t.Fatalf("custom AssembleConnect = %#v, %v", customConfigs, err)
	}

	for _, tc := range []struct {
		label string
		cfg   Config
		want  bool
	}{
		{"magpie audio", magpieConfigs[0], true},
		{"magpie no-audio", magpieConfigs[1], false},
		{"custom audio", customConfigs[0], true},
		{"custom no-audio", customConfigs[1], false},
	} {
		rehydrated := roundTripPersist(t, tc.cfg)
		if got := ModelSupportsAudio(rehydrated); got != tc.want {
			t.Errorf("%s after persist: ModelSupportsAudio = %v, want %v", tc.label, got, tc.want)
		}
		built, err := BuildModel(rehydrated, ModelBuildOptions{})
		if err != nil {
			t.Fatalf("%s BuildModel error = %v", tc.label, err)
		}
		if caps, _ := model.CapabilitiesOf(built.Model); caps.AudioInput != tc.want {
			t.Errorf("%s built AudioInput = %v, want %v", tc.label, caps.AudioInput, tc.want)
		}
	}
}
