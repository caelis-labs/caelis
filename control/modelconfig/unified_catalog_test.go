package modelconfig

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

const unifiedModelsDevFixture = `{
  "openai": {
    "models": {
      "gpt-6.3-astra": {
        "id": "gpt-6.3-astra",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "pdf", "audio"], "output": ["text"]},
        "limit": {"context": 1050000, "input": 922000, "output": 128000}
      },
      "gpt-6.4-remote": {
        "id": "gpt-6.4-remote",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "audio"], "output": ["text"]},
        "limit": {"context": 1500000, "input": 1300000, "output": 200000}
      }
    }
  },
  "xiaomi": {
    "models": {
      "mimo-v2.6-pro": {
        "id": "mimo-v2.6-pro",
        "reasoning": true,
        "reasoning_options": [{"type": "toggle"}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "audio", "video"], "output": ["text"]},
        "limit": {"context": 1048576, "output": 131072}
      }
    }
  }
}`

func newFixtureCatalogStore(t *testing.T, body string, fetches *atomic.Int32) *modelcatalog.Store {
	t.Helper()
	store := modelcatalog.NewStore(modelcatalog.StoreOptions{
		CachePath: modelcatalog.DefaultCachePath(t.TempDir()),
		HTTPClient: &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if fetches != nil {
				fetches.Add(1)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}, "ETag": {`"fixture-v1"`}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
	})
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestCrossChannelSharedCanonicalKeyPreservesAuthRouteUpstreamIDAndConstraints(t *testing.T) {
	t.Parallel()
	var fetches atomic.Int32
	catalog := newFixtureCatalogStore(t, unifiedModelsDevFixture, &fetches)
	if _, err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	// 1. ChatGPT login with gpt-6.3-astra (minimal account response -> filled from shared openai/gpt-6.3-astra + ChatGPT specials).
	chatGPTClient := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return modelconfigHTTPResponse(r, 200, `{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3 Astra","visibility":"list"}]}`), nil
	})}
	chatGPTConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "chatgpt",
		HTTPClient: chatGPTClient,
		Models:     []ModelSelection{{Name: "gpt-6.3-astra"}},
	}, ConnectOptions{
		Authenticate: func(context.Context, AuthenticateRequest) error { return nil },
		ChatGPTModels: func(ctx context.Context) ([]SelectableModel, error) {
			return ChatGPTModelsWithCatalog(ctx, chatGPTClient, catalog)
		},
	})
	if err != nil || len(chatGPTConfigs) != 1 {
		t.Fatalf("chatgpt connect = %#v, %v", chatGPTConfigs, err)
	}
	cg := chatGPTConfigs[0]
	if cg.Provider != "chatgpt" || cg.API != model.APIChatGPT || cg.AuthType != model.AuthOAuthToken || cg.CredentialRef != ChatGPTOAuthCredentialRef || cg.Model != "gpt-6.3-astra" {
		t.Fatalf("chatgpt auth/route/id changed: %+v", cg)
	}
	if cg.ContextWindowTokens != 1050000 || cg.MaxInputTokens != 922000 || cg.MaxOutputLimit != 128000 || cg.MaxOutputTok != 128000 {
		t.Fatalf("chatgpt Astra limits = ctx:%d in:%d out:%d limit:%d", cg.ContextWindowTokens, cg.MaxInputTokens, cg.MaxOutputTok, cg.MaxOutputLimit)
	}
	if !slices.Equal(cg.ReasoningLevels, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}) {
		t.Fatalf("chatgpt Astra reasoning = %v, want ChatGPT specials", cg.ReasoningLevels)
	}
	if !SupportsSpeedMode(cg, "fast") {
		t.Fatal("chatgpt Astra lost Fast speed mode")
	}
	if !ModelSupportsImages(cg) || ModelSupportsAudio(cg) {
		t.Fatalf("chatgpt Astra media = img:%t audio:%t, want img:true audio:false (#480 boundary)", ModelSupportsImages(cg), ModelSupportsAudio(cg))
	}

	// 2. Magpie gateway with sparse openai/gpt-6.3-astra and codex/gpt-6.3-astra (no modalities declared).
	magpieClient := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return modelconfigHTTPResponse(r, 200, `{"data":[{"id":"openai/gpt-6.3-astra"},{"id":"codex/gpt-6.3-astra"}]}`), nil
	})}
	magpieConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "magpie",
		BaseURL:    "https://magpie-proxy.invalid/v1",
		APIKey:     "magpie-key",
		HTTPClient: magpieClient,
		Models:     []ModelSelection{{Name: "openai/gpt-6.3-astra"}, {Name: "codex/gpt-6.3-astra"}},
	}, ConnectOptions{})
	if err != nil || len(magpieConfigs) != 2 {
		t.Fatalf("magpie connect = %#v, %v", magpieConfigs, err)
	}
	for i, wantModel := range []string{"openai/gpt-6.3-astra", "codex/gpt-6.3-astra"} {
		mc := magpieConfigs[i]
		if mc.Provider != "magpie" || mc.API != model.APIOpenAIResponses || mc.BaseURL != "https://magpie-proxy.invalid/v1" || mc.Model != wantModel {
			t.Fatalf("magpie[%d] identity changed: %+v", i, mc)
		}
		if mc.ContextWindowTokens != 1050000 || mc.MaxInputTokens != 922000 || mc.MaxOutputLimit != 128000 || mc.MaxOutputTok != 128000 {
			t.Fatalf("magpie[%d] Astra limits = ctx:%d in:%d out:%d limit:%d", i, mc.ContextWindowTokens, mc.MaxInputTokens, mc.MaxOutputTok, mc.MaxOutputLimit)
		}
		if !slices.Equal(mc.ReasoningLevels, []string{"low", "medium", "high", "xhigh", "max"}) {
			t.Fatalf("magpie[%d] reasoning = %v, must not inherit ChatGPT specials", i, mc.ReasoningLevels)
		}
		if SupportsSpeedMode(mc, "fast") {
			t.Fatalf("magpie[%d] leaked official Fast mode", i)
		}
		if !ModelSupportsImages(mc) || ModelSupportsAudio(mc) {
			t.Fatalf("magpie[%d] media = img:%t audio:%t, want img:true audio:false without declaration (#480)", i, ModelSupportsImages(mc), ModelSupportsAudio(mc))
		}
	}

	// 3. Hidden / custom proxy channels with same bare model name "gpt-6.3-astra"
	//    on two distinct protocols/URLs (custom-responses and custom-chat).
	proxyRespConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:  catalog,
		Provider: "custom-responses",
		BaseURL:  "https://hidden-a.invalid/v1",
		APIKey:   "key-a",
		Models:   []ModelSelection{{Name: "gpt-6.3-astra"}, {Name: "gpt-6.4-remote"}},
	}, ConnectOptions{})
	if err != nil || len(proxyRespConfigs) != 2 {
		t.Fatalf("custom-responses connect = %#v, %v", proxyRespConfigs, err)
	}
	proxyChatConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:  catalog,
		Provider: "custom-chat",
		BaseURL:  "https://hidden-b.invalid/v1",
		APIKey:   "key-b",
		Models:   []ModelSelection{{Name: "gpt-6.3-astra"}},
	}, ConnectOptions{})
	if err != nil || len(proxyChatConfigs) != 1 {
		t.Fatalf("custom-chat connect = %#v, %v", proxyChatConfigs, err)
	}

	// Verify remote-only models.dev entry (gpt-6.4-remote) resolved on hidden proxy.
	remoteCfg := proxyRespConfigs[1]
	if remoteCfg.Model != "gpt-6.4-remote" || remoteCfg.ContextWindowTokens != 1500000 || remoteCfg.MaxInputTokens != 1300000 || remoteCfg.MaxOutputTok != 200000 || remoteCfg.MaxOutputLimit != 200000 {
		t.Fatalf("remote models.dev entry on hidden proxy = %+v", remoteCfg)
	}
	if !ModelSupportsImages(remoteCfg) || ModelSupportsAudio(remoteCfg) || SupportsSpeedMode(remoteCfg, "fast") {
		t.Fatalf("remote hidden proxy constraints violated: img=%t audio=%t fast=%t", ModelSupportsImages(remoteCfg), ModelSupportsAudio(remoteCfg), SupportsSpeedMode(remoteCfg, "fast"))
	}

	// All same-name models across ChatGPT, Magpie, and both custom proxies keep
	// distinct IDs and valid unambiguous public selectors.
	all := append([]Config{cg}, magpieConfigs...)
	all = append(all, proxyRespConfigs...)
	all = append(all, proxyChatConfigs...)
	if err := ValidatePublicSelectors(all); err != nil {
		t.Fatalf("same-name models across channels collided: %v", err)
	}

	// 4. Wire transport constraint: Xiaomi MiMo declares "audio" in models.dev,
	//    but APIMimo does not support inline audio transport (#480 boundary).
	mimoConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:  catalog,
		Provider: "xiaomi",
		APIKey:   "mimo-key",
		Models:   []ModelSelection{{Name: "mimo-v2.6-pro"}},
	}, ConnectOptions{})
	if err != nil || len(mimoConfigs) != 1 {
		t.Fatalf("xiaomi connect = %#v, %v", mimoConfigs, err)
	}
	if ModelSupportsAudio(mimoConfigs[0]) {
		t.Fatal("xiaomi APIMimo advertised audio despite unsupported wire transport")
	}
	if mimoConfigs[0].MaxOutputLimit != 131072 || mimoConfigs[0].MaxOutputTok != 32768 {
		t.Fatalf("mimo default budget vs ceiling = budget:%d limit:%d, want 32768/131072", mimoConfigs[0].MaxOutputTok, mimoConfigs[0].MaxOutputLimit)
	}

	// 5. Inference hot path must never trigger network fetches on catalog.
	beforeHotPath := fetches.Load()
	for _, cfg := range all {
		_ = ModelSupportsImages(cfg)
		_ = ModelSupportsAudio(cfg)
		_ = SpeedModesForConfig(cfg)
		_ = ReasoningLevelsForConfig(cfg)
		if _, err := BuildModel(cfg, ModelBuildOptions{}); err != nil {
			t.Fatalf("BuildModel(%s) error = %v", cfg.ID, err)
		}
	}
	if fetches.Load() != beforeHotPath {
		t.Fatalf("inference hot path triggered %d catalog fetches, want 0", fetches.Load()-beforeHotPath)
	}
}

func TestCapabilityPrecedenceExplicitOverConnectionOverModelsDevOverBuiltin(t *testing.T) {
	t.Parallel()
	catalog := newFixtureCatalogStore(t, unifiedModelsDevFixture, nil)
	if _, err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	no, yes := false, true

	// Connection declares context=300000, max_output=64000, modalities=[text], reasoning=false.
	// Explicit selection overrides context=600000, max_output=96000, image=true, audio=true.
	magpieClient := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"data":[{"id":"openai/gpt-6.3-astra","context_window":300000,"max_output_tokens":64000,"reasoning":false,"modalities":{"input":["text"]}}]}`
		return modelconfigHTTPResponse(r, 200, body), nil
	})}

	// Without explicit overrides: connection declaration beats models.dev (1.05M/128k/image=true/reasoning=true).
	connConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "magpie",
		BaseURL:    "https://gateway.invalid/v1",
		APIKey:     "k",
		HTTPClient: magpieClient,
		Models:     []ModelSelection{{Name: "openai/gpt-6.3-astra"}},
	}, ConnectOptions{})
	if err != nil || len(connConfigs) != 1 {
		t.Fatalf("connection precedence connect = %#v, %v", connConfigs, err)
	}
	cc := connConfigs[0]
	if cc.ContextWindowTokens != 300000 || cc.MaxInputTokens != 0 || cc.MaxOutputLimit != 64000 || cc.ReasoningMode != modelcatalog.ReasoningModeNone || ModelSupportsImages(cc) || ModelSupportsAudio(cc) {
		t.Fatalf("connection declaration did not beat models.dev: %+v", cc)
	}

	// With explicit overrides: explicit field beats connection declaration AND models.dev.
	explicitConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "magpie",
		BaseURL:    "https://gateway.invalid/v1",
		APIKey:     "k",
		HTTPClient: magpieClient,
		Models: []ModelSelection{{
			Name:                "openai/gpt-6.3-astra",
			ContextWindowTokens: 600000,
			MaxOutputTokens:     96000,
			ImageInput:          &yes,
			AudioInput:          &yes,
			ReasoningLevels:     []string{"low", "high"},
			ReasoningEffort:     "high",
		}},
	}, ConnectOptions{})
	if err != nil || len(explicitConfigs) != 1 {
		t.Fatalf("explicit precedence connect = %#v, %v", explicitConfigs, err)
	}
	ec := explicitConfigs[0]
	if ec.ContextWindowTokens != 600000 || ec.MaxOutputTok != 96000 || !ModelSupportsImages(ec) || !ModelSupportsAudio(ec) || ec.ReasoningEffort != "high" || !slices.Equal(ec.ReasoningLevels, []string{"low", "high"}) {
		t.Fatalf("explicit override did not win: %+v", ec)
	}

	// ChatGPT explicit max_output_tokens from /v1/models is not clamped to 32k,
	// and unlisted models in models.dev are still rejected unless account-visible.
	chatGPTClient := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"models":[{"slug":"gpt-6.3-astra","visibility":"list","max_output_tokens":128000,"input_modalities":["text","image"]},{"slug":"gpt-6.4-remote","visibility":"hide"}]}`
		return modelconfigHTTPResponse(r, 200, body), nil
	})}
	opts := ConnectOptions{
		Authenticate: func(context.Context, AuthenticateRequest) error { return nil },
		ChatGPTModels: func(ctx context.Context) ([]SelectableModel, error) {
			return ChatGPTModelsWithCatalog(ctx, chatGPTClient, catalog)
		},
	}
	if _, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "chatgpt",
		HTTPClient: chatGPTClient,
		Models:     []ModelSelection{{Name: "gpt-6.4-remote"}},
	}, opts); err == nil {
		t.Fatal("ChatGPT accepted hidden model merely because it existed in models.dev")
	}
	cgConfigs, err := AssembleConnect(t.Context(), ConnectRequest{
		Catalog:    catalog,
		Provider:   "chatgpt",
		HTTPClient: chatGPTClient,
		Models:     []ModelSelection{{Name: "gpt-6.3-astra", ImageInput: &no}},
	}, opts)
	if err != nil || len(cgConfigs) != 1 {
		t.Fatalf("chatgpt explicit connect = %#v, %v", cgConfigs, err)
	}
	if cgConfigs[0].MaxOutputTok != 128000 || cgConfigs[0].MaxOutputLimit != 128000 || ModelSupportsImages(cgConfigs[0]) {
		t.Fatalf("chatgpt output/override = %+v, want max_output=128000 and explicit image=false", cgConfigs[0])
	}
}

func TestThirdPartyOpenAIBaseURLDoesNotEnableAudioOrFast(t *testing.T) {
	t.Parallel()
	const thirdPartyURL = "https://proxy.example/v1"
	yes := true

	// 1. Direct RestoreSavedCapabilities and NormalizeConfig on third-party BaseURL.
	directRestored := RestoreSavedCapabilities(Config{
		Provider: "openai",
		API:      model.APIOpenAI,
		BaseURL:  thirdPartyURL,
		Model:    "gpt-6.3-astra",
	})
	if ModelSupportsAudio(directRestored) || SupportsSpeedMode(directRestored, "fast") {
		t.Fatalf("direct RestoreSavedCapabilities on third-party openai enabled audio/fast: %+v", directRestored)
	}
	directNormalized := NormalizeConfig(Config{
		Provider: "openai",
		API:      model.APIOpenAI,
		BaseURL:  thirdPartyURL,
		Model:    "gpt-6.3-astra",
	})
	if ModelSupportsAudio(directNormalized) || SupportsSpeedMode(directNormalized, "fast") {
		t.Fatalf("direct NormalizeConfig on third-party openai enabled audio/fast: %+v", directNormalized)
	}

	// 2. Separated ProviderEndpointConfig merged via MergeConfigProviderEndpoint
	//    (including both custom endpoint ID and default "openai" endpoint ID, and
	//    even when NormalizeConfig is called before merging).
	for _, endpointID := range []string{"openai", "openai@proxy"} {
		ep := ProviderEndpointConfig{
			ID:       endpointID,
			Provider: "openai",
			API:      model.APIOpenAI,
			BaseURL:  thirdPartyURL,
			Token:    "sk-proxy",
		}
		saved := Config{
			Provider:           "openai",
			ProviderEndpointID: endpointID,
			Model:              "gpt-6.3-astra",
		}
		preNormalized := NormalizeConfig(saved)
		for _, candidate := range []Config{saved, preNormalized} {
			merged := MergeConfigProviderEndpoint(candidate, ep)
			if ModelSupportsAudio(merged) || SupportsSpeedMode(merged, "fast") {
				t.Fatalf("endpoint %q third-party MergeConfigProviderEndpoint enabled audio/fast: %+v", endpointID, merged)
			}
			built, err := BuildModel(merged, ModelBuildOptions{})
			if err != nil {
				t.Fatalf("BuildModel(%q) error = %v", endpointID, err)
			}
			if caps, _ := model.CapabilitiesOf(built.Model); caps.AudioInput {
				t.Fatalf("built third-party openai model (%q) leaked AudioInput=true", endpointID)
			}
		}
	}

	// 3. Explicit AudioInput=true on third-party openai endpoint is preserved.
	explicitAudio := MergeConfigProviderEndpoint(Config{
		Provider:           "openai",
		ProviderEndpointID: "openai@proxy",
		Model:              "gpt-6.3-astra",
		AudioInput:         &yes,
	}, ProviderEndpointConfig{
		ID:       "openai@proxy",
		Provider: "openai",
		API:      model.APIOpenAI,
		BaseURL:  thirdPartyURL,
		Token:    "sk-proxy",
	})
	if !ModelSupportsAudio(explicitAudio) {
		t.Fatalf("explicit AudioInput=true lost on third-party openai: %+v", explicitAudio)
	}
	if SupportsSpeedMode(explicitAudio, "fast") {
		t.Fatalf("third-party openai must not enable Fast even with explicit audio: %+v", explicitAudio)
	}
	builtExplicit, err := BuildModel(explicitAudio, ModelBuildOptions{})
	if err != nil {
		t.Fatalf("BuildModel(explicit audio) error = %v", err)
	}
	if caps, _ := model.CapabilitiesOf(builtExplicit.Model); !caps.AudioInput {
		t.Fatal("built explicit-audio third-party openai model lost AudioInput=true")
	}

	// 4. Official OpenAI endpoint retains direct audio + Fast; ChatGPT keeps #480 boundary.
	official := MergeConfigProviderEndpoint(Config{
		Provider:           "openai",
		ProviderEndpointID: "openai",
		Model:              "gpt-6.3-astra",
	}, ProviderEndpointConfig{
		ID:       "openai",
		Provider: "openai",
		API:      model.APIOpenAI,
		BaseURL:  "https://api.openai.com/v1",
		Token:    "sk-official",
	})
	if !ModelSupportsAudio(official) || !SupportsSpeedMode(official, "fast") {
		t.Fatalf("official openai lost audio or fast: %+v", official)
	}
	builtOfficial, err := BuildModel(official, ModelBuildOptions{})
	if err != nil {
		t.Fatalf("BuildModel(official) error = %v", err)
	}
	if caps, _ := model.CapabilitiesOf(builtOfficial.Model); !caps.AudioInput {
		t.Fatal("built official openai model lost AudioInput=true")
	}

	chatgpt := RestoreSavedCapabilities(Config{
		Provider: "chatgpt",
		API:      model.APIChatGPT,
		BaseURL:  ChatGPTOAuthBaseURL,
		Model:    "gpt-6.3-astra",
	})
	if ModelSupportsAudio(chatgpt) || !SupportsSpeedMode(chatgpt, "fast") {
		t.Fatalf("chatgpt #480 boundary/fast regressed: %+v", chatgpt)
	}
}

func TestAccountListLocalAndUnknownSelectionAsync(t *testing.T) {
	started := make(chan struct{}, 2)
	catalog := modelcatalog.NewStore(modelcatalog.StoreOptions{HTTPClient: &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != modelcatalog.DefaultModelsDevURL {
			t.Error("unexpected catalog target")
		}
		started <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}})
	defer catalog.Close()
	client := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return modelconfigHTTPResponse(r, 200, `{"models":[{"slug":"gpt-private","visibility":"list"},{"slug":"hidden","visibility":"hide"}]}`), nil
	})}
	rows, err := ChatGPTModelsWithCatalog(t.Context(), client, catalog)
	if err != nil || len(rows) != 1 || rows[0].Name != "gpt-private" {
		t.Fatalf("unexpected account list %v: %v", rows, err)
	}
	known, err := ResolveModelDefaultsForConnect(t.Context(), catalog, "chatgpt", "", "gpt-6.3-astra")
	if err != nil || known.ContextWindowTokens != 1050000 {
		t.Fatalf("builtin defaults %v: %v", known, err)
	}
	select {
	case <-started:
		t.Fatal("list or known model started catalog request")
	default:
	}
	done := make(chan error, 1)
	go func() {
		for range 2 {
			if _, err := ResolveModelDefaultsForConnect(t.Context(), catalog, "chatgpt", "", "gpt-private"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("selection waited for blocked catalog")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing background refresh")
	}
}

func TestReasoningTrueWithoutOptionsStaysModeNoneEndToEnd(t *testing.T) {
	t.Parallel()
	const payload = `{
	  "openai": {
	    "models": {
	      "o3-unlabeled": {
	        "id": "o3-unlabeled",
	        "reasoning": true,
	        "tool_call": true,
	        "modalities": {"input": ["text", "image"], "output": ["text"]},
	        "limit": {"context": 200000, "output": 100000}
	      }
	    }
	  }
	}`
	catalog := newFixtureCatalogStore(t, payload, nil)
	if _, err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	defaults, known := resolveModelDefaults(catalog, "openai", model.APIOpenAI, "https://api.openai.com/v1", "o3-unlabeled", connectionCapabilityDeclaration{})
	if !known {
		t.Fatal("o3-unlabeled should resolve from models.dev catalog")
	}
	if defaults.ReasoningMode != modelcatalog.ReasoningModeNone || len(defaults.ReasoningLevels) != 0 || defaults.DefaultReasoningEffort != "" {
		t.Fatalf("defaults reasoning = mode:%q levels:%v default:%q, want none with no fabricated efforts", defaults.ReasoningMode, defaults.ReasoningLevels, defaults.DefaultReasoningEffort)
	}
	if defaults.MaxOutputTokens != 32768 {
		t.Fatalf("defaults.MaxOutputTokens = %d, want 32768 reasoning budget", defaults.MaxOutputTokens)
	}

	restored := RestoreSavedCapabilitiesWithCatalog(catalog, Config{
		Provider: "openai",
		API:      model.APIOpenAI,
		BaseURL:  "https://api.openai.com/v1",
		Model:    "o3-unlabeled",
		Token:    "sk-test",
	})
	if restored.ReasoningMode != modelcatalog.ReasoningModeNone || len(restored.ReasoningLevels) != 0 || restored.DefaultReasoningEffort != "" || restored.MaxOutputTok != 32768 {
		t.Fatalf("restored = %+v", restored)
	}

	built, err := BuildModel(restored, ModelBuildOptions{Catalog: catalog})
	if err != nil {
		t.Fatalf("BuildModel() error = %v", err)
	}
	if built.DefaultReasoningEffort != "" || built.MinimumReasoningEffort != "" {
		t.Fatalf("built reasoning = default:%q min:%q, want empty", built.DefaultReasoningEffort, built.MinimumReasoningEffort)
	}
}

func TestLateCatalogCannotChangeAcceptedImageTools(t *testing.T) {
	const name = "gpt-4.1"
	catalog := newFixtureCatalogStore(t, strings.ReplaceAll(unifiedModelsDevFixture, "gpt-6.4-remote", name), nil)
	req := ConnectRequest{Provider: "custom-chat", BaseURL: "https://provider.invalid/v1", APIKey: "fixture", Models: []ModelSelection{{Name: name}}}
	configs, err := AssembleConnect(t.Context(), req, ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := configs[0]
	if ModelImageInput(cfg) != nil {
		t.Fatal("expected an unknown initial image capability")
	}
	if _, err = catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	req.Catalog = catalog
	updated, err := AssembleConnect(t.Context(), req, ConnectOptions{})
	if err != nil || !ModelSupportsImagesWithCatalog(catalog, updated[0]) {
		t.Fatalf("reconnect did not adopt image support: %v", err)
	}
	data, err := json.Marshal(SanitizePersistedConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var saved Config
	if err = json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	restored := MergeConfigProviderEndpointWithCatalog(catalog, saved, ProviderEndpointFromConfig(cfg))
	if ModelImageInputWithCatalog(catalog, cfg) != nil || restored.ImageInput != nil || ModelSupportsImagesWithCatalog(catalog, restored) {
		t.Fatal("late refresh changed accepted image capability")
	}
}

func TestCatalogFallbackPreservesExplicitAndAccountValues(t *testing.T) {
	const name = "gpt-6.4-remote"
	catalog := newFixtureCatalogStore(t, unifiedModelsDevFixture, nil)
	if _, err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	explicit := ModelSelection{Name: name, ContextWindowTokens: 240000, MaxOutputTokens: 8192, ReasoningLevels: []string{}, ImageInput: boolPointer(false), AudioInput: boolPointer(false)}
	configs, err := AssembleConnect(t.Context(), ConnectRequest{Provider: "custom-responses", BaseURL: "https://proxy.invalid/v1", APIKey: "fixture", Models: []ModelSelection{explicit}}, ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := CompleteCatalogFallback(catalog, configs[0])
	if got.ContextWindowTokens != 240000 || got.MaxInputTokens != 0 || got.MaxOutputTok != 8192 || got.MaxOutputLimit != 200000 || got.ReasoningMode != "none" || got.ImageInput == nil || *got.ImageInput || got.AudioInput == nil || *got.AudioInput {
		t.Fatal("overrode explicit selection or missed output ceiling")
	}
	old := configs[0]
	old.CatalogFallback = CatalogFallback{}
	if CompleteCatalogFallback(catalog, old).MaxOutputLimit != 0 {
		t.Fatal("changed an original pin")
	}
	client := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return modelconfigHTTPResponse(r, 200, `{"models":[{"slug":"gpt-6.4-remote","visibility":"list","input_modalities":["text"],"supported_reasoning_levels":[],"context_window":120000,"max_output_tokens":7000}]}`), nil
	})}
	account, err := AssembleConnect(t.Context(), ConnectRequest{Provider: "chatgpt", Models: []ModelSelection{{Name: name}}}, ConnectOptions{
		Authenticate:  func(context.Context, AuthenticateRequest) error { return nil },
		ChatGPTModels: func(ctx context.Context) ([]SelectableModel, error) { return ChatGPTModels(ctx, client) },
	})
	if err != nil {
		t.Fatal(err)
	}
	got = CompleteCatalogFallback(catalog, account[0])
	if got.ContextWindowTokens != 120000 || got.WorkingWindow() != 114000 || got.MaxInputTokens != 0 || got.MaxOutputLimit != 7000 || got.MaxOutputTok != 7000 || got.ReasoningMode != "none" || got.ImageInput == nil || *got.ImageInput || got.AudioInput == nil || *got.AudioInput {
		t.Fatal("overrode account declaration")
	}
}
