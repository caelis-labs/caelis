package modelconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

type chatGPTModel struct {
	Slug       string   `json:"slug"`
	Display    string   `json:"display_name"`
	Visibility string   `json:"visibility"`
	Context    int      `json:"context_window"`
	MaxContext int      `json:"max_context_window"`
	Percent    int      `json:"effective_context_window_percent"`
	MaxOutput  int      `json:"max_output_tokens"`
	Modalities []string `json:"input_modalities"`
	Efforts    []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	DefaultEffort string `json:"default_reasoning_level"`
}

// ChatGPTModels reads the selected grant's current picker using offline catalog
// fallback when no runtime catalog store is supplied. Do not cache account
// visibility across requests: a grant can change independently of Host revision.
func ChatGPTModels(ctx context.Context, client *http.Client) ([]SelectableModel, error) {
	return ChatGPTModelsWithCatalog(ctx, client, nil)
}

// ChatGPTModelsWithCatalog reads the authenticated account's visible models
// from ChatGPT /v1/models and fills omitted metadata from the unified catalog
// (on-demand models.dev -> lightweight built-in -> safe defaults).
func ChatGPTModelsWithCatalog(ctx context.Context, client *http.Client, catalog *modelcatalog.Store) ([]SelectableModel, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ChatGPTOAuthBaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ChatGPT model catalog: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Models []chatGPTModel `json:"models"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("ChatGPT model catalog: %w", err)
	}
	visible := make([]chatGPTModel, 0, len(payload.Models))
	slugs := make([]string, 0, len(payload.Models))
	for _, entry := range payload.Models {
		name := strings.TrimSpace(entry.Slug)
		if entry.Visibility != "list" || name == "" {
			continue
		}
		visible = append(visible, entry)
		slugs = append(slugs, name)
	}
	if len(visible) == 0 {
		return nil, fmt.Errorf("no visible ChatGPT models for this account")
	}
	ensureCatalogForConnect(ctx, catalog, "chatgpt", model.APIChatGPT, ChatGPTOAuthBaseURL, slugs...)
	models := make([]SelectableModel, 0, len(visible))
	for _, entry := range visible {
		name := strings.TrimSpace(entry.Slug)
		defaults := entry.defaultsWithCatalog(catalog, name)
		models = append(models, SelectableModel{
			Name:             name,
			DisplayName:      strings.TrimSpace(entry.Display),
			Detail:           name,
			Defaults:         defaults,
			MetadataComplete: true,
			ImageInputKnown:  defaults.ImageInput != nil,
		})
	}
	return uniqueSelectableModels(models), nil
}

func (entry chatGPTModel) defaults(name string) ModelDefaults {
	return entry.defaultsWithCatalog(nil, name)
}

func (entry chatGPTModel) defaultsWithCatalog(catalog *modelcatalog.Store, name string) ModelDefaults {
	var declared connectionCapabilityDeclaration
	window := entry.Context
	if window <= 0 {
		window = entry.MaxContext
	}
	recommended := 0
	if window > 0 {
		percent := entry.Percent
		if percent <= 0 || percent > 100 {
			percent = 95
		}
		declared.ContextWindowTokens = max(window, entry.MaxContext)
		recommended = window/100*percent + window%100*percent/100
	}
	if entry.MaxOutput > 0 {
		declared.MaxOutputTokens = entry.MaxOutput
	}
	if entry.Modalities != nil {
		declared.ImageInput = boolPointer(containsModality(entry.Modalities, "image"))
		declared.AudioInput = boolPointer(containsModality(entry.Modalities, "audio"))
	}
	if entry.Efforts != nil {
		levels := make([]string, 0, len(entry.Efforts))
		for _, level := range entry.Efforts {
			levels = append(levels, level.Effort)
		}
		declared.ReasoningLevels = levels
		declared.DefaultReasoningEffort = entry.DefaultEffort
	}
	defaults, _ := resolveModelDefaults(catalog, "chatgpt", model.APIChatGPT, ChatGPTOAuthBaseURL, name, declared)
	if recommended > 0 && recommended < defaults.ContextWindowTokens {
		defaults.RecommendedWindowTokens = recommended
	}
	return defaults
}
