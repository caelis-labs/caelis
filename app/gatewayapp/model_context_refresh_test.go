package gatewayapp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	sdkruntime "github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/modelprofile/builder"
	"github.com/caelis-labs/caelis/control/placement"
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

	// Explicitly seed the cache before checking local channel projections.
	if _, err := stack.Models().RefreshModelCatalog(t.Context()); err != nil {
		t.Fatal(err)
	}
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

func TestOfflineRestoreFromHostModelsDevCacheEndToEnd(t *testing.T) {
	storeDir := t.TempDir()
	cachePath := modelcatalog.DefaultCachePath(storeDir)
	// Populate <storeDir>/control/models-dev-cache.json through the real Store
	// writer using a models.dev payload containing a model absent from the
	// built-in lightweight catalog, then tear down the writer so all subsequent
	// loads and builds run strictly offline against the persisted cache file.
	const modelsDevSeed = `{
	  "openai": {
	    "models": {
	      "gpt-6.9-cached": {
	        "id": "gpt-6.9-cached",
	        "reasoning": true,
	        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
	        "tool_call": true,
	        "structured_output": true,
	        "modalities": {"input": ["text", "image", "audio"], "output": ["text"]},
	        "limit": {"context": 750000, "input": 650000, "output": 100000}
	      }
	    }
	  }
	}`
	seedStore := modelcatalog.NewStore(modelcatalog.StoreOptions{
		CachePath:   cachePath,
		EndpointURL: "https://models.dev/api.json",
		HTTPClient: &http.Client{
			Transport: stubCatalogRoundTripper(func(req *http.Request) (*http.Response, error) {
				h := make(http.Header)
				h.Set("Content-Type", "application/json")
				h.Set("ETag", `"cached-v1"`)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(modelsDevSeed)),
					Request:    req,
				}, nil
			}),
		},
	})
	if res, err := seedStore.Refresh(t.Context()); err != nil || res.Status != modelcatalog.RefreshUpdated {
		t.Fatalf("seed models.dev cache failed: %+v, %v", res, err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatal(err)
	}

	// Provision managed API keys for both endpoints so ResolveModel builds real SDK models.
	creds, err := credentialstore.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	officialRef := credentialstore.BuildReference("openai", "openai")
	proxyRef := credentialstore.BuildReference("openai", "openai@proxy")
	if err := creds.Put(t.Context(), officialRef, "sk-official-test"); err != nil {
		t.Fatal(err)
	}
	if err := creds.Put(t.Context(), proxyRef, "sk-proxy-test"); err != nil {
		t.Fatal(err)
	}

	// Write a real v2 config.json with separated provider_endpoints and omitted
	// capabilities, plus one explicit false/none/numeric override record and one
	// third-party openai gpt-6.3-astra record.
	rawConfig := fmt.Sprintf(`{
	  "schema_version": 2,
	  "configuration_revision": 1,
	  "models": {
	    "provider_endpoints": [
	      {
	        "id": "openai",
	        "provider": "openai",
	        "api": "openai",
	        "base_url": "https://api.openai.com/v1",
	        "credential_ref": %q,
	        "auth_type": "api_key"
	      },
	      {
	        "id": "openai@proxy",
	        "provider": "openai",
	        "endpoint_id": "proxy",
	        "api": "openai",
	        "base_url": "https://proxy.example/v1",
	        "credential_ref": %q,
	        "auth_type": "api_key"
	      }
	    ],
	    "configs": [
	      {
	        "id": "openai/openai/gpt-6.9-cached",
	        "alias": "openai/gpt-6.9-cached",
	        "provider_endpoint_id": "openai",
	        "model": "gpt-6.9-cached"
	      },
	      {
	        "id": "openai@proxy/openai/gpt-6.9-cached",
	        "alias": "openai/gpt-6.9-cached",
	        "provider_endpoint_id": "openai@proxy",
	        "model": "gpt-6.9-cached"
	      },
	      {
	        "id": "openai/explicit-override",
	        "alias": "explicit-override",
	        "provider_endpoint_id": "openai",
	        "model": "gpt-6.9-cached",
	        "context_window_tokens": 300000,
	        "max_output_tokens": 4096,
	        "reasoning_mode": "none",
	        "image_input": false,
	        "audio_input": false
	      },
	      {
	        "id": "openai@proxy/openai/gpt-6.3-astra",
	        "alias": "openai/gpt-6.3-astra",
	        "provider_endpoint_id": "openai@proxy",
	        "model": "gpt-6.3-astra"
	      }
	    ]
	  }
	}`, officialRef, proxyRef)
	if err := os.WriteFile(filepath.Join(storeDir, "config.json"), []byte(rawConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify standalone offline configstore.New(storeDir).Load() also restores
	// omitted fields from <storeDir>/control/models-dev-cache.json without network.
	standaloneDoc, err := configstore.New(storeDir).Load()
	if err != nil {
		t.Fatalf("standalone configstore.Load() error = %v", err)
	}
	if len(standaloneDoc.Models.Configs) != 4 {
		t.Fatalf("standalone loaded %d configs, want 4", len(standaloneDoc.Models.Configs))
	}
	if got := standaloneDoc.Models.Configs[0]; got.ContextWindowTokens != 750000 || got.MaxInputTokens != 650000 || got.MaxOutputTok != 100000 ||
		got.ImageInput == nil || !*got.ImageInput || got.AudioInput == nil || !*got.AudioInput ||
		got.ReasoningMode != modelcatalog.ReasoningModeEffort || !slices.Equal(got.ReasoningLevels, []string{"low", "medium", "high"}) || got.DefaultReasoningEffort != "medium" {
		t.Fatalf("standalone official restore = %+v", got)
	}
	if got := standaloneDoc.Models.Configs[1]; got.AudioInput != nil && *got.AudioInput {
		t.Fatalf("standalone third-party openai restore leaked AudioInput=true: %+v", got)
	}
	if got := standaloneDoc.Models.Configs[2]; got.ContextWindowTokens != 300000 || got.MaxOutputTok != 4096 ||
		got.ReasoningMode != modelcatalog.ReasoningModeNone || got.ImageInput == nil || *got.ImageInput || got.AudioInput == nil || *got.AudioInput {
		t.Fatalf("standalone explicit override mutated: %+v", got)
	}

	// Build a full Host Stack whose ModelCatalog fails on any HTTP call and
	// counts network attempts, proving load -> lookup -> BuildModel is strictly offline.
	var networkHits atomic.Int32
	catalogStore := modelcatalog.NewStore(modelcatalog.StoreOptions{
		CachePath:   cachePath,
		EndpointURL: "https://models.dev/api.json",
		HTTPClient: &http.Client{
			Transport: stubCatalogRoundTripper(func(req *http.Request) (*http.Response, error) {
				networkHits.Add(1)
				return nil, fmt.Errorf("unexpected network fetch %s", req.URL)
			}),
		},
	})
	stack, err := newGatewayAppTestStack(t, Config{
		StoreDir:     storeDir,
		ModelCatalog: catalogStore,
	})
	if err != nil {
		t.Fatalf("newGatewayAppTestStack: %v", err)
	}

	type windowInspector interface {
		ContextWindowTokens() int
	}
	type inputInspector interface {
		MaxInputTokens() int
	}

	// 1. Official OpenAI saved record restores all omitted fields into built SDK model.
	officialCfg, ok := stack.Models().Config("openai/openai/gpt-6.9-cached")
	if !ok {
		t.Fatal("official cached model missing")
	}
	if officialCfg.ContextWindowTokens != 750000 || officialCfg.MaxInputTokens != 650000 || officialCfg.MaxOutputTok != 100000 || officialCfg.MaxOutputLimit != 100000 ||
		officialCfg.ReasoningMode != modelcatalog.ReasoningModeEffort || !slices.Equal(officialCfg.ReasoningLevels, []string{"low", "medium", "high"}) || officialCfg.DefaultReasoningEffort != "medium" {
		t.Fatalf("official restored config = %+v", officialCfg)
	}
	officialBuilt, err := stack.composition.lookup.ResolveModel(t.Context(), officialCfg.ID, 0)
	if err != nil {
		t.Fatalf("ResolveModel(official) error = %v", err)
	}
	officialCaps, declared := model.CapabilitiesOf(officialBuilt.Model)
	if !declared || !officialCaps.ImageInput || !officialCaps.AudioInput {
		t.Fatalf("official built capabilities = %+v (declared=%t), want image=true audio=true", officialCaps, declared)
	}
	if w, ok := officialBuilt.Model.(windowInspector); !ok || w.ContextWindowTokens() != 750000 {
		t.Fatalf("official built context window = %#v, want 750000", w)
	}
	if in, ok := officialBuilt.Model.(inputInspector); !ok || in.MaxInputTokens() != 650000 {
		t.Fatalf("official built max input = %#v, want 650000", in)
	}
	if officialBuilt.DefaultReasoningEffort != "medium" || officialBuilt.MinimumReasoningEffort != "low" {
		t.Fatalf("official built reasoning = default:%q min:%q, want medium/low", officialBuilt.DefaultReasoningEffort, officialBuilt.MinimumReasoningEffort)
	}

	// 2. Third-party OpenAI proxy restores image/reasoning/limits from local cache,
	//    but keeps audio disabled and Fast disabled.
	proxyCfg, ok := stack.Models().Config("openai@proxy/openai/gpt-6.9-cached")
	if !ok {
		t.Fatal("proxy cached model missing")
	}
	if proxyCfg.ContextWindowTokens != 750000 || proxyCfg.MaxInputTokens != 650000 || proxyCfg.MaxOutputTok != 100000 ||
		!slices.Equal(proxyCfg.ReasoningLevels, []string{"low", "medium", "high"}) || proxyCfg.DefaultReasoningEffort != "medium" {
		t.Fatalf("proxy restored config = %+v", proxyCfg)
	}
	if modelconfig.SupportsSpeedModeWithCatalog(catalogStore, proxyCfg, "fast") {
		t.Fatalf("third-party openai proxy enabled Fast mode: %+v", proxyCfg)
	}
	proxyBuilt, err := stack.composition.lookup.ResolveModel(t.Context(), proxyCfg.ID, 0)
	if err != nil {
		t.Fatalf("ResolveModel(proxy) error = %v", err)
	}
	proxyCaps, _ := model.CapabilitiesOf(proxyBuilt.Model)
	if !proxyCaps.ImageInput || proxyCaps.AudioInput {
		t.Fatalf("proxy built capabilities = %+v, want image=true audio=false", proxyCaps)
	}

	// 3. Explicit false/none/300000/4096 overrides remain intact through load and build.
	overrideCfg, ok := stack.Models().Config("openai/explicit-override")
	if !ok {
		t.Fatal("explicit override model missing")
	}
	if overrideCfg.ContextWindowTokens != 300000 || overrideCfg.MaxOutputTok != 4096 || overrideCfg.ReasoningMode != modelcatalog.ReasoningModeNone || overrideCfg.DefaultReasoningEffort != "" {
		t.Fatalf("explicit override config mutated = %+v", overrideCfg)
	}
	overrideBuilt, err := stack.composition.lookup.ResolveModel(t.Context(), overrideCfg.ID, 0)
	if err != nil {
		t.Fatalf("ResolveModel(override) error = %v", err)
	}
	overrideCaps, _ := model.CapabilitiesOf(overrideBuilt.Model)
	if overrideCaps.ImageInput || overrideCaps.AudioInput {
		t.Fatalf("explicit override built capabilities = %+v, want image=false audio=false", overrideCaps)
	}
	if w, ok := overrideBuilt.Model.(windowInspector); !ok || w.ContextWindowTokens() != 300000 {
		t.Fatalf("explicit override context window = %#v, want 300000", w)
	}
	if overrideBuilt.DefaultReasoningEffort != "" || overrideBuilt.MinimumReasoningEffort != "" {
		t.Fatalf("explicit reasoning_mode=none leaked effort: default=%q min=%q", overrideBuilt.DefaultReasoningEffort, overrideBuilt.MinimumReasoningEffort)
	}

	// 4. Third-party OpenAI proxy with built-in gpt-6.3-astra does not enable audio or Fast.
	proxyAstraCfg, ok := stack.Models().Config("openai@proxy/openai/gpt-6.3-astra")
	if !ok {
		t.Fatal("proxy astra model missing")
	}
	if modelconfig.SupportsSpeedModeWithCatalog(catalogStore, proxyAstraCfg, "fast") {
		t.Fatalf("third-party openai proxy gpt-6.3-astra enabled Fast: %+v", proxyAstraCfg)
	}
	proxyAstraBuilt, err := stack.composition.lookup.ResolveModel(t.Context(), proxyAstraCfg.ID, 0)
	if err != nil {
		t.Fatalf("ResolveModel(proxy astra) error = %v", err)
	}
	if caps, _ := model.CapabilitiesOf(proxyAstraBuilt.Model); !caps.ImageInput || caps.AudioInput {
		t.Fatalf("third-party openai proxy gpt-6.3-astra capabilities = %+v, want image=true audio=false", caps)
	}

	if networkHits.Load() != 0 {
		t.Fatalf("offline load/lookup/build triggered %d network requests, want 0", networkHits.Load())
	}
}

func TestMainAndChildWorkingWindowsReachCompaction(t *testing.T) {
	store := configstore.New(t.TempDir())
	doc := AppConfig{Models: persistedModelConfig{Configs: []ModelConfig{
		{Provider: "ollama", Model: "parent", ContextWindowTokens: 1050000, RecommendedWindowTokens: 258400, WorkingWindowTokens: 180000, MaxInputTokens: 922000, MaxOutputLimit: 128000, MaxOutputTok: 32768},
		{Provider: "ollama", Model: "child", ContextWindowTokens: 475000, MaxInputTokens: 400000, MaxOutputLimit: 75000, MaxOutputTok: 8192},
	}}}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := newModelLookupFromDocument(saved, 128000)
	if err != nil {
		t.Fatal(err)
	}
	composition := &runtimeComposition{lookup: lookup}
	for i, want := range []int{180000, 475000} {
		cfg := saved.Models.Configs[i]
		byAlias, err := lookup.ResolveModel(t.Context(), cfg.Alias, 0)
		if err != nil {
			t.Fatal(err)
		}
		merged, err := lookup.ResolveConfig(cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		placed, err := lookup.ResolveModelConfig(t.Context(), merged, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, llm := range []model.LLM{byAlias.Model, placed.Model} {
			usage := sdkruntime.EvaluateModelRequestBudget(llm, &model.Request{}, defaultCompactionConfig(128000))
			if usage.ContextWindowTokens != want || usage.EffectiveInputBudget >= want || usage.EffectiveInputBudget <= 0 || composition.currentContextWindowTokensForAlias(cfg.Alias) != want {
				t.Fatalf("%s usage %+v", cfg.Alias, usage)
			}
		}
		original := doc.Models.Configs[i]
		if cfg.ContextWindowTokens != original.ContextWindowTokens || cfg.MaxInputTokens != original.MaxInputTokens || cfg.MaxOutputTok != original.MaxOutputTok || cfg.MaxOutputLimit != original.MaxOutputLimit {
			t.Fatalf("physical limits changed: %+v", cfg)
		}
	}
}

func TestChildPlacementSurvivesLateCatalogRefresh(t *testing.T) {
	ctx := t.Context()
	req := modelconfig.ConnectRequest{Provider: "custom-chat", BaseURL: "https://provider.invalid/v1", APIKey: "fixture", Models: []modelconfig.ModelSelection{{Name: "gpt-4.1"}}}
	configs, err := modelconfig.AssembleConnect(ctx, req, modelconfig.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := configs[0]
	cfg.Token = ""
	cfg.PersistToken = false
	cfg.CredentialRef = "apikey:custom:test"
	profile, err := builder.FromProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	catalog := modelcatalog.NewStore(modelcatalog.StoreOptions{HTTPClient: &http.Client{Transport: stubCatalogRoundTripper(func(*http.Request) (*http.Response, error) {
		const data = `{"openai":{"models":{"gpt-4.1":{"id":"gpt-4.1","modalities":{"input":["text","image"],"output":["text"]},"limit":{"context":1047576,"output":32768}}}}}`
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}})
	t.Cleanup(func() { _ = catalog.Close() })
	store := configstore.NewWithCatalog(t.TempDir(), catalog)
	doc := AppConfig{Models: persistedModelConfig{Configs: []ModelConfig{cfg}}, ModelProfiles: modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}}}
	if _, err = store.CompareAndSave(ctx, doc); err != nil {
		t.Fatal(err)
	}
	read := func() placement.Snapshot {
		saved, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		return newPlacementSnapshotWithCatalog(saved, catalog).placement
	}
	before := read()
	frozen, err := placement.ResolveProfile(before, profile.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// The catalog completes after self selection, before the child resolves its target.
	if _, err = catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	after := read()
	if err = placement.ValidateFrozen(after, frozen); err != nil {
		t.Fatalf("output ceiling %d -> %d: %v", before.Models[0].MaxOutputLimit, after.Models[0].MaxOutputLimit, err)
	}
	req.Catalog = catalog
	updated, err := modelconfig.AssembleConnect(ctx, req, modelconfig.ConnectOptions{})
	if err != nil || updated[0].MaxOutputLimit != 32768 {
		t.Fatalf("reconnect: %+v %v", updated, err)
	}
	after.Models[0].MaxOutputLimit = updated[0].MaxOutputLimit
	if err = placement.ValidateFrozen(after, frozen); err == nil {
		t.Fatal("accepted a changed connection")
	}
}

func TestPendingCatalogReopensOfflineThroughHost(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	catalog := modelcatalog.NewStore(modelcatalog.StoreOptions{CachePath: modelcatalog.DefaultCachePath(root), HTTPClient: &http.Client{Transport: stubCatalogRoundTripper(func(r *http.Request) (*http.Response, error) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		const data = `{"openai":{"models":{"gpt-6.4-remote":{"reasoning":true,"reasoning_options":[{"type":"effort","values":["low","medium","high"]}],"modalities":{"input":["text","image","audio"],"output":["text"]},"limit":{"context":750000,"input":650000,"output":100000}}}}}`
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}})
	defer catalog.Close()
	store := configstore.NewWithCatalog(root, catalog)
	configs, err := modelconfig.AssembleConnect(ctx, modelconfig.ConnectRequest{Catalog: catalog, Provider: "custom-chat", BaseURL: "https://proxy.invalid/v1", APIKey: "fixture", Models: []modelconfig.ModelSelection{{Name: "gpt-6.4-remote"}}}, modelconfig.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cfg := configs[0]
	cfg.Token, cfg.PersistToken, cfg.CredentialRef = "", false, "apikey:custom:test"
	profile, err := builder.FromProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	doc := AppConfig{Models: persistedModelConfig{Configs: []ModelConfig{cfg}}, ModelProfiles: modelprofile.Configuration{Profiles: []modelprofile.ModelProfile{profile}}}
	if _, err = store.CompareAndSave(ctx, doc); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := placement.ResolveProfile(newPlacementSnapshotWithCatalog(before, catalog).placement, profile.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	// Join the background write (or explicitly confirm the same fixture).
	if _, err = catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	runtimeSnapshot := ptrToRuntimeConfigSnapshot(after, catalog)
	if err = placement.ValidateFrozen(newPlacementSnapshotWithCatalog(*runtimeSnapshot, catalog).placement, frozen); err != nil {
		t.Fatal(err)
	}
	reopened := configstore.New(root)
	loaded, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := newModelLookupFromDocumentWithCatalog(loaded, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := lookup.ResolveConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContextWindowTokens != 750000 || got.MaxInputTokens != 650000 || got.MaxOutputTok != 100000 || got.MaxOutputLimit != 100000 || got.CatalogFallback != (modelconfig.CatalogFallback{}) || !got.CapabilitiesPinned || got.AudioInput != nil || len(got.SpeedModes) > 0 {
		t.Fatalf("unexpected offline limits %d/%d/%d/%d or proxy capabilities", got.ContextWindowTokens, got.MaxInputTokens, got.MaxOutputTok, got.MaxOutputLimit)
	}
	lookup.resolveAPIKey = func(context.Context, string) (string, error) { return "fixture", nil }
	built, err := lookup.ResolveModel(ctx, got.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	caps, ok := model.CapabilitiesOf(built.Model)
	window, hasWindow := built.Model.(interface{ ContextWindowTokens() int })
	if !ok || !caps.ImageInput || caps.AudioInput || !hasWindow || window.ContextWindowTokens() != 750000 || built.DefaultReasoningEffort != "medium" {
		t.Fatal("SDK did not receive the recovered proxy capabilities")
	}
	if _, err = reopened.CompareAndSave(ctx, loaded); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(modelcatalog.DefaultCachePath(root)); err != nil {
		t.Fatal(err)
	}
	saved, err := configstore.New(root).Load()
	if err != nil || saved.Models.Configs[0].ContextWindowTokens != 750000 {
		t.Fatalf("upgraded snapshot not retained: %v", err)
	}
}
