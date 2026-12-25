package gatewayapp

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

func TestReloadedModelUsesSavedWindowBeforeCatalogDefault(t *testing.T) {
	images := true
	for _, tc := range []struct {
		config        ModelConfig
		defaultWindow int
		saved         []int
	}{
		{
			config: ModelConfig{Provider: "chatgpt", Model: "gpt-6.1-sol", BaseURL: modelconfig.ChatGPTOAuthBaseURL,
				CredentialRef: modelconfig.ChatGPTOAuthCredentialRef, MaxOutputTok: 32768},
			defaultWindow: 1050000,
			saved:         []int{0, 258400, 475000, 272000, 500000, 1000000},
		},
		{
			config:        ModelConfig{Provider: "openrouter", Model: "anthropic/claude-sonnet-4", ImageInput: &images},
			defaultWindow: 128000,
			saved:         []int{0, 1000000, 500000},
		},
	} {
		for _, saved := range tc.saved {
			t.Run(fmt.Sprintf("%s/%d", tc.config.Provider, saved), func(t *testing.T) {
				cfg := tc.config
				cfg.ContextWindowTokens = saved
				cfg = modelconfig.NormalizeConfig(cfg)
				store := configstore.New(t.TempDir())
				if _, err := store.CompareAndSave(t.Context(), AppConfig{Models: persistedModelConfig{Configs: []ModelConfig{cfg}}}); err != nil {
					t.Fatal(err)
				}
				doc, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				want := saved
				if want == 0 {
					want = tc.defaultWindow
				}
				if len(doc.Models.Configs) != 1 || doc.Models.Configs[0].ContextWindowTokens != want {
					t.Fatalf("saved models = %#v, want window %d", doc.Models.Configs, want)
				}
				lookup, err := newModelLookupFromDocument(doc, 128000)
				if err != nil {
					t.Fatal(err)
				}
				for _, selector := range []string{cfg.ID, cfg.Alias} {
					resolved, err := lookup.ResolveConfig(selector)
					if err != nil || resolved.Model != cfg.Model || resolved.ContextWindowTokens != want || !modelconfig.ModelSupportsImages(resolved) {
						t.Fatalf("ResolveConfig(%q) = %#v, %v, want model with images and window %d", selector, resolved, err, want)
					}
				}
			})
		}
	}
}

type stubCatalogRoundTripper func(*http.Request) (*http.Response, error)

func (f stubCatalogRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestHostModelCatalogSyncRefreshAndExistingConnectionPolicy(t *testing.T) {
	var (
		mu      sync.Mutex
		calls   int
		etag    = `"v1"`
		payload = `{
			"openai": {
				"id": "openai",
				"models": {
					"gpt-6.3-astra": {
						"id": "gpt-6.3-astra",
						"modalities": {"input": ["text", "image", "audio"], "output": ["text"]},
						"limit": {"context": 1050000, "input": 922000, "output": 128000},
						"reasoning": true,
						"reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}]
					},
					"gpt-6.4-remote": {
						"id": "gpt-6.4-remote",
						"modalities": {"input": ["text", "image", "audio"], "output": ["text"]},
						"limit": {"context": 1200000, "input": 1000000, "output": 200000},
						"reasoning": true,
						"reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}]
					}
				}
			}
		}`
	)

	storeDir := t.TempDir()
	cachePath := modelcatalog.DefaultCachePath(storeDir)
	catalogStore := modelcatalog.NewStore(modelcatalog.StoreOptions{
		CachePath:   cachePath,
		EndpointURL: "https://models.dev/api.json",
		HTTPClient: &http.Client{
			Transport: stubCatalogRoundTripper(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				if req.Header.Get("If-None-Match") == etag {
					h := make(http.Header)
					h.Set("ETag", etag)
					return &http.Response{
						StatusCode: http.StatusNotModified,
						Header:     h,
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				h := make(http.Header)
				h.Set("ETag", etag)
				h.Set("Content-Type", "application/json")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(payload)),
					Request:    req,
				}, nil
			}),
		},
	})

	// Seed an existing saved connection with legacy 258400 / 32768 limits using the
	// canonical endpoint identity produced by AssembleConnect for custom-responses.
	seeded, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
		Provider: "custom-responses",
		BaseURL:  "https://proxy.example.test/v1",
		APIKey:   "sk-proxy",
		Models: []modelconfig.ModelSelection{{
			Name:                "openai/gpt-6.3-astra",
			ContextWindowTokens: 258400,
			MaxOutputTokens:     32768,
		}},
	}, modelconfig.ConnectOptions{})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seed AssembleConnect: %v, len=%d", err, len(seeded))
	}
	legacySaved := seeded[0]
	legacySaved.CredentialRef = "apikey:custom:test"
	legacySaved.Token = ""
	legacySaved.PersistToken = false
	endpoint := modelconfig.SanitizePersistedProviderEndpoint(modelconfig.ProviderEndpointFromConfig(legacySaved))
	legacySaved = modelconfig.SanitizePersistedConfig(legacySaved)
	cfgStore := configstore.New(storeDir)
	if _, err := cfgStore.CompareAndSave(t.Context(), AppConfig{
		Models: persistedModelConfig{
			ProviderEndpoints: []ProviderEndpointConfig{endpoint},
			Configs:           []ModelConfig{legacySaved},
		},
	}); err != nil {
		t.Fatalf("seed legacy config: %v", err)
	}

	stack, err := newGatewayAppTestStack(t, Config{
		StoreDir:     storeDir,
		ModelCatalog: catalogStore,
	})
	if err != nil {
		t.Fatalf("newGatewayAppTestStack: %v", err)
	}

	// Hot path read of existing connection must not contact models.dev and must keep saved limits.
	resolvedExisting, ok := stack.Models().Config(legacySaved.ID)
	if !ok {
		t.Fatalf("Models().Config(%q) not found", legacySaved.ID)
	}
	if resolvedExisting.ContextWindowTokens != 258400 || resolvedExisting.MaxOutputTok != 32768 {
		t.Fatalf("existing saved limits mutated: window=%d max_out=%d", resolvedExisting.ContextWindowTokens, resolvedExisting.MaxOutputTok)
	}
	if modelconfig.ModelSupportsAudio(resolvedExisting) {
		t.Fatal("proxy custom-responses saved connection must not auto-enable audio input")
	}
	mu.Lock()
	callsAfterHotRead := calls
	mu.Unlock()
	if callsAfterHotRead != 0 {
		t.Fatalf("hot read triggered %d models.dev fetches, want 0", callsAfterHotRead)
	}

	// On-demand ResolveModelDefaults fetches models.dev once, persists atomic cache, and enforces channel boundaries.
	defaultsProxy, err := stack.Models().ResolveModelDefaults(t.Context(), "custom-responses", "https://proxy.example.test/v1", "openai/gpt-6.4-remote")
	if err != nil {
		t.Fatalf("ResolveModelDefaults(proxy): %v", err)
	}
	if defaultsProxy.ContextWindowTokens != 1200000 || defaultsProxy.MaxInputTokens != 1000000 || defaultsProxy.MaxOutputTokens != 200000 || defaultsProxy.MaxOutputLimit != 200000 {
		t.Fatalf("proxy defaults = %+v, want 1200000/1000000/200000", defaultsProxy)
	}
	if defaultsProxy.AudioInput != nil && *defaultsProxy.AudioInput {
		t.Fatalf("proxy defaults AudioInput = %v, want not auto-enabled without proxy declaration", *defaultsProxy.AudioInput)
	}
	defaultsOfficial, err := stack.Models().ResolveModelDefaults(t.Context(), "custom-responses", "https://api.openai.com/v1", "gpt-6.4-remote")
	if err != nil {
		t.Fatalf("ResolveModelDefaults(official): %v", err)
	}
	if defaultsOfficial.AudioInput == nil || !*defaultsOfficial.AudioInput {
		t.Fatalf("official OpenAI Responses defaults AudioInput = %v, want true", defaultsOfficial.AudioInput)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected persisted cache at %s: %v", cachePath, err)
	}

	// Conditional manual refresh: 304 Not Modified first, then 200 Updated.
	res304, err := stack.Models().RefreshModelCatalog(t.Context())
	if err != nil || res304.Status != modelcatalog.RefreshNotModified {
		t.Fatalf("first manual refresh = %+v, err=%v; want not_modified", res304, err)
	}

	mu.Lock()
	etag = `"v2"`
	payload = strings.ReplaceAll(payload, `"context": 1200000`, `"context": 1300000`)
	mu.Unlock()

	res200, err := stack.Models().RefreshModelCatalog(t.Context())
	if err != nil || res200.Status != modelcatalog.RefreshUpdated {
		t.Fatalf("second manual refresh = %+v, err=%v; want updated", res200, err)
	}

	// Existing saved connection remains untouched even after manual refresh.
	afterRefresh, ok := stack.Models().Config(legacySaved.ID)
	if !ok {
		t.Fatalf("Models().Config(%q) not found after refresh", legacySaved.ID)
	}
	if afterRefresh.ContextWindowTokens != 258400 || afterRefresh.MaxOutputTok != 32768 {
		t.Fatalf("existing connection changed after refresh: window=%d max_out=%d", afterRefresh.ContextWindowTokens, afterRefresh.MaxOutputTok)
	}

	// Reconnecting through AssembleConnect adopts refreshed models.dev limits while preserving stable ID and upstream model.
	reconnected, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{
		Catalog:  catalogStore,
		Provider: "custom-responses",
		BaseURL:  "https://proxy.example.test/v1",
		APIKey:   "sk-proxy",
		Models:   []modelconfig.ModelSelection{{Name: "openai/gpt-6.3-astra"}},
	}, modelconfig.ConnectOptions{})
	if err != nil || len(reconnected) != 1 {
		t.Fatalf("AssembleConnect(reconnect): %v, len=%d", err, len(reconnected))
	}
	if reconnected[0].ID != legacySaved.ID || reconnected[0].Model != "openai/gpt-6.3-astra" {
		t.Fatalf("reconnected identity = %q / %q, want %q / openai/gpt-6.3-astra", reconnected[0].ID, reconnected[0].Model, legacySaved.ID)
	}
	if reconnected[0].ContextWindowTokens != 1050000 || reconnected[0].MaxInputTokens != 922000 || reconnected[0].MaxOutputTok != 128000 || reconnected[0].MaxOutputLimit != 128000 {
		t.Fatalf("reconnected limits = %+v, want 1050000/922000/128000", reconnected[0])
	}
	if filepath.Dir(cachePath) != filepath.Join(storeDir, "control") {
		t.Fatalf("cachePath = %q, want under <storeDir>/control", cachePath)
	}
}
