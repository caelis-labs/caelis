package modelconfig

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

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
