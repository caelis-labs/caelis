package providers

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

func TestDiscoverResponsesModelsUsesModelsEndpoint(t *testing.T) {
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("request = %s %s, want GET /v1/models", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"test-model","context_window":65536}]}`)
	}))
	defer server.Close()
	models, err := DiscoverModels(t.Context(), Config{
		API: model.APIOpenAIResponses, BaseURL: server.URL + "/v1", HTTPClient: server.Client(),
		Auth: AuthConfig{Type: model.AuthAPIKey, Token: "token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].Name != "test-model" || models[0].ContextWindowTokens != 65536 {
		t.Fatalf("models = %#v", models)
	}
}

func TestDiscoverGeminiModels_UsesAPIKeyHeader(t *testing.T) {
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "token" {
			t.Fatalf("expected x-goog-api-key header, got %q", got)
		}
		if got := r.URL.Query().Get("key"); got != "" {
			t.Fatalf("did not expect key query param, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-flash","inputTokenLimit":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer server.Close()

	got, err := discoverGeminiModels(context.Background(), server.Client(), Config{
		Provider:   "gemini",
		API:        model.APIGemini,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
		Auth: AuthConfig{
			Type:  model.AuthAPIKey,
			Token: "token",
		},
	}, "token")
	if err != nil {
		t.Fatalf("discoverGeminiModels failed: %v", err)
	}
	if len(got) != 1 || got[0].Name != "gemini-2.5-flash" {
		t.Fatalf("unexpected models: %+v", got)
	}
}

func TestDiscoverOpenRouterModels_ParsesOpenRouterShapeAndConfiguredHeaders(t *testing.T) {
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			t.Fatalf("expected bearer auth header, got %q", got)
		}
		if got := r.Header.Get("HTTP-Referer"); got != "https://example.com/caelis" {
			t.Fatalf("expected HTTP-Referer header, got %q", got)
		}
		if got := r.Header.Get("X-Title"); got != "caelis" {
			t.Fatalf("expected X-Title header, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"openai/gpt-4o-mini","context_length":128000,"top_provider":{"max_completion_tokens":16384},"supported_parameters":["tools","reasoning"],"architecture":{"input_modalities":["text","image"],"output_modalities":["text"]}}]}`)
	}))
	defer server.Close()

	got, err := discoverOpenAIModels(context.Background(), server.Client(), Config{
		Provider:   "openrouter",
		API:        model.APIOpenRouter,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
		Headers: map[string]string{
			"HTTP-Referer": "https://example.com/caelis",
			"X-Title":      "caelis",
		},
		Auth: AuthConfig{
			Type:  model.AuthAPIKey,
			Token: "token",
		},
	}, "token")
	if err != nil {
		t.Fatalf("discoverOpenAIModels failed: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("unexpected models: %+v", got)
	}
	if got[0].Name != "openai/gpt-4o-mini" {
		t.Fatalf("unexpected model name %+v", got[0])
	}
	if got[0].ContextWindowTokens != 128000 {
		t.Fatalf("expected context length 128000, got %+v", got[0])
	}
	if got[0].MaxOutputTokens != 16384 {
		t.Fatalf("expected max output 16384, got %+v", got[0])
	}
	if len(got[0].Capabilities) == 0 {
		t.Fatalf("expected capabilities parsed, got %+v", got[0])
	}
	if got[0].ImageInput == nil || !*got[0].ImageInput {
		t.Fatalf("expected ImageInput=true from architecture.input_modalities, got %v", got[0].ImageInput)
	}
	if got[0].AudioInput == nil || *got[0].AudioInput {
		t.Fatalf("expected AudioInput=false from architecture.input_modalities, got %v", got[0].AudioInput)
	}
}

func TestDiscoverOpenAIModelsParsesInputModalities(t *testing.T) {
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[
			{"id":"m-modalities-audio","modalities":{"input":["text","image","audio"]}},
			{"id":"m-top-level-audio","input_modalities":["text","AUDIO"]},
			{"id":"m-arch-audio","architecture":{"input_modalities":["text","audio"]}},
			{"id":"m-text-image","modalities":{"input":["text","image"]}},
			{"id":"m-unknown"}
		]}`)
	}))
	defer server.Close()

	models, err := DiscoverModels(t.Context(), Config{
		API: model.APIOpenAIResponses, BaseURL: server.URL + "/v1", HTTPClient: server.Client(),
		Auth: AuthConfig{Type: model.AuthAPIKey, Token: "token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]RemoteModel{}
	for _, m := range models {
		byName[m.Name] = m
	}
	yes, no := true, false
	for _, tc := range []struct {
		name  string
		image *bool
		audio *bool
	}{
		{"m-modalities-audio", &yes, &yes},
		{"m-top-level-audio", &no, &yes},
		{"m-arch-audio", &no, &yes},
		{"m-text-image", &yes, &no},
		{"m-unknown", nil, nil},
	} {
		got, ok := byName[tc.name]
		if !ok {
			t.Fatalf("missing model %q", tc.name)
		}
		if (got.ImageInput == nil) != (tc.image == nil) || (got.ImageInput != nil && *got.ImageInput != *tc.image) {
			t.Errorf("%s ImageInput = %v, want %v", tc.name, got.ImageInput, tc.image)
		}
		if (got.AudioInput == nil) != (tc.audio == nil) || (got.AudioInput != nil && *got.AudioInput != *tc.audio) {
			t.Errorf("%s AudioInput = %v, want %v", tc.name, got.AudioInput, tc.audio)
		}
	}
}
