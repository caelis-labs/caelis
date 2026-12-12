package gatewayapp

import (
	"fmt"
	"testing"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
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
			config: ModelConfig{Provider: "openai-codex", Model: "gpt-6.1-sol", BaseURL: modelconfig.CodexOAuthBaseURL,
				CredentialRef: modelconfig.CodexOAuthCredentialRef, MaxOutputTok: 32768},
			defaultWindow: 258400,
			saved:         []int{0, 475000, 272000, 500000, 1000000},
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
