package modelconfig

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

func TestChatGPT61ConnectContextDefaultsAndExplicitOverrides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		provider        string
		model           string
		declaredContext int
		window          int
		want            int
	}{
		{model: "gpt-6.3-astra", provider: "chatgpt", want: 1050000},
		{model: "gpt-6.3-astra", provider: "chatgpt", declaredContext: 272000, want: 258400},
		{model: "gpt-6.1-sol", provider: "chatgpt", want: 1050000},
		{model: "gpt-6.1-sol", provider: "chatgpt", declaredContext: 272000, want: 258400},
		{model: "gpt-6.1-sol", provider: "chatgpt", window: 258400, want: 258400},
		{model: "gpt-6.1-sol", provider: "chatgpt", window: 500000, want: 500000},
		{model: "gpt-6.1-sol", provider: "chatgpt", window: 1000000, want: 1000000},
		{model: "gpt-6.1-terra", provider: "chatgpt", want: 1050000},
		{model: "gpt-6.1-terra", provider: "chatgpt", declaredContext: 500000, want: 475000},
		{model: "gpt-6.1-terra", provider: "chatgpt", window: 258400, want: 258400},
	} {
		t.Run(tc.model+"/"+tc.provider+"/"+strconv.Itoa(tc.declaredContext)+"/"+strconv.Itoa(tc.window), func(t *testing.T) {
			modelsFn := func(context.Context) ([]SelectableModel, error) {
				entry := chatGPTModel{Context: tc.declaredContext}
				return []SelectableModel{{Name: tc.model, Defaults: entry.defaults(tc.model)}}, nil
			}
			configs, err := AssembleConnect(context.Background(), ConnectRequest{
				Provider:   tc.provider,
				HTTPClient: &http.Client{},
				Models:     []ModelSelection{{Name: tc.model, ContextWindowTokens: tc.window}},
			}, ConnectOptions{ChatGPTModels: modelsFn, Authenticate: func(context.Context, AuthenticateRequest) error { return nil }})
			if err != nil || len(configs) != 1 {
				t.Fatalf("AssembleConnect() = %#v, %v", configs, err)
			}
			cfg := configs[0]
			if cfg.ContextWindowTokens != tc.want || cfg.Model != tc.model {
				t.Fatalf("connected config = %#v, want original model ID and window %d", cfg, tc.want)
			}
			resolved, err := BuildModel(cfg, ModelBuildOptions{FallbackContextWindow: 128000})
			if err != nil {
				t.Fatal(err)
			}
			window, ok := resolved.Model.(interface{ ContextWindowTokens() int })
			if !ok || window.ContextWindowTokens() != tc.want {
				t.Fatalf("built model = %#v, want context window %d", window, tc.want)
			}
			if tc.provider == "chatgpt" {
				if cfg.Alias != "chatgpt/"+tc.model || cfg.API != model.APIChatGPT {
					t.Fatalf("subscription route = %#v", cfg)
				}
			}
			selected, ok, err := ResolveSelector(configs, cfg.Alias)
			if err != nil || !ok || selected.ID != cfg.ID {
				t.Fatalf("ResolveSelector(%q) = %#v, %t, %v", cfg.Alias, selected, ok, err)
			}
		})
	}
}

func TestBuildSol61ContextWindowPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		configured int
		override   int
		want       int
	}{
		{name: "host fallback", want: 128000},
		{name: "refreshed canonical window", configured: 1050000, want: 1050000},
		{name: "saved old preset", configured: 258400, want: 258400},
		{name: "saved old terra preset", configured: 475000, want: 475000},
		{name: "explicit model window", configured: 500000, want: 500000},
		{name: "runtime override", configured: 475000, override: 1000000, want: 1000000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := BuildModel(Config{
				Provider:            "chatgpt",
				Model:               "gpt-6.1-sol",
				HTTPClient:          &http.Client{},
				ContextWindowTokens: tc.configured,
			}, ModelBuildOptions{FallbackContextWindow: 128000, OverrideContextWindow: tc.override})
			if err != nil {
				t.Fatal(err)
			}
			window, ok := resolved.Model.(interface{ ContextWindowTokens() int })
			if !ok || window.ContextWindowTokens() != tc.want {
				t.Fatalf("built window = %#v, %t, want %d", window, ok, tc.want)
			}
		})
	}
}
