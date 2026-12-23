package controladapter

import (
	"context"
	"strings"
	"testing"
)

func TestConnectCatalogKeepsGrokProviderAndACPAgentSeparate(t *testing.T) {
	providers := completeConnectProviders(context.Background(), nil, "account", "grok", 10)
	if len(providers) != 1 || providers[0].Value != "grok" || !providers[0].NoAuth {
		t.Fatalf("Grok provider candidates = %#v", providers)
	}
	agents := completeConnectACPAgents("grok", 10)
	if len(agents) != 1 || agents[0].Value != "grok" {
		t.Fatalf("Grok ACP candidates = %#v", agents)
	}
}

func TestConnectCatalogSeparatesAccountAndAPIKeyProviders(t *testing.T) {
	account, err := completeConnectArgs(context.Background(), nil, "connect-provider-account", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"chatgpt", "grok"} {
		if !slashCandidatesHaveValue(account, want) {
			t.Fatalf("account providers = %#v, want %q", account, want)
		}
	}
	if slashCandidatesHaveValue(account, "ollama") {
		t.Fatalf("account providers = %#v, should not include Ollama", account)
	}

	apiKey, err := completeConnectArgs(context.Background(), nil, "connect-provider-api-key", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slashCandidatesHaveValue(apiKey, "ollama") {
		t.Fatalf("API-key providers = %#v, want Ollama", apiKey)
	}
	for _, hidden := range []string{"chatgpt", "grok"} {
		if slashCandidatesHaveValue(apiKey, hidden) {
			t.Fatalf("API-key providers = %#v, should not include account provider %q", apiKey, hidden)
		}
	}

	sources := completeConnectSources("", 10)
	for _, want := range []string{"account", "api-key", "acp"} {
		if !slashCandidatesHaveValue(sources, want) {
			t.Fatalf("connect sources = %#v, want %q", sources, want)
		}
	}
	if slashCandidatesHaveValue(sources, "disconnect") {
		t.Fatalf("connect sources = %#v, should not include disconnect", sources)
	}
}

func TestConnectCatalogMarksDefaultProviderCredentialReusable(t *testing.T) {
	t.Parallel()

	called := false
	driver := &assembler{deps: &runtimeDeps{Model: ModelRuntimeDeps{
		HasReusableAuthFn: func(_ context.Context, provider string, baseURL string) bool {
			called = true
			if provider != "deepseek" || baseURL != "https://api.deepseek.com/anthropic" {
				t.Fatalf("HasReusableAuthFn(%q, %q)", provider, baseURL)
			}
			return true
		},
	}}}

	providers := completeConnectProviders(context.Background(), driver, "api-key", "deepseek", 10)
	if !called {
		t.Fatal("HasReusableAuthFn was not called")
	}
	if len(providers) != 1 || providers[0].Value != "deepseek" || !providers[0].NoAuth {
		t.Fatalf("DeepSeek provider candidates = %#v, want reusable auth", providers)
	}
	if !strings.Contains(providers[0].Detail, "configured auth") {
		t.Fatalf("DeepSeek provider detail = %q, want configured auth", providers[0].Detail)
	}
	called = false
	endpoints := completeConnectBaseURL(context.Background(), driver, "deepseek", "", 10)
	if !called || len(endpoints) != 1 || endpoints[0].Display != "default" ||
		endpoints[0].Value != "https://api.deepseek.com/anthropic" || !endpoints[0].NoAuth {
		t.Fatalf("DeepSeek endpoints = %#v, want the default with reusable auth", endpoints)
	}
}
