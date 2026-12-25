package modelconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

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

// ChatGPTModels reads the selected grant's current picker. Do not cache these
// results across requests: a grant can change independently of Host revision.
func ChatGPTModels(ctx context.Context, client *http.Client) ([]SelectableModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ChatGPTOAuthBaseURL+"/models", nil)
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
	var catalog struct {
		Models []chatGPTModel `json:"models"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&catalog); err != nil {
		return nil, fmt.Errorf("ChatGPT model catalog: %w", err)
	}
	var models []SelectableModel
	for _, entry := range catalog.Models {
		name := strings.TrimSpace(entry.Slug)
		if entry.Visibility != "list" || name == "" {
			continue
		}
		defaults := entry.defaults(name)
		models = append(models, SelectableModel{Name: name, DisplayName: strings.TrimSpace(entry.Display), Detail: name, Defaults: defaults, MetadataComplete: true, ImageInputKnown: defaults.ImageInput != nil})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no visible ChatGPT models for this account")
	}
	return uniqueSelectableModels(models), nil
}

func (entry chatGPTModel) defaults(name string) ModelDefaults {
	d, _ := ResolveModelDefaultsForEndpoint("chatgpt", ChatGPTOAuthBaseURL, name)
	window := entry.Context
	if window <= 0 {
		window = entry.MaxContext
	}
	if window > 0 {
		percent := entry.Percent
		if percent <= 0 || percent > 100 {
			percent = 95
		}
		d.ContextWindowTokens = window * percent / 100
	}
	if entry.MaxOutput > 0 {
		d.MaxOutputTokens = min(d.MaxOutputTokens, entry.MaxOutput)
	}
	if d.MaxOutputTokens >= d.ContextWindowTokens {
		d.MaxOutputTokens = max(1, d.ContextWindowTokens/4)
	}
	if entry.Modalities != nil {
		d.ImageInput = boolPointer(containsModality(entry.Modalities, "image"))
		d.AudioInput = boolPointer(containsModality(entry.Modalities, "audio"))
	}
	if entry.Efforts != nil {
		var levels []string
		for _, level := range entry.Efforts {
			levels = append(levels, level.Effort)
		}
		d.ReasoningLevels = NormalizeReasoningLevels(levels)
		d.ReasoningMode = modelcatalog.ReasoningModeNone
		d.DefaultReasoningEffort = ""
		if len(d.ReasoningLevels) > 0 {
			d.ReasoningMode = modelcatalog.ReasoningModeEffort
			d.DefaultReasoningEffort = modelcatalog.NormalizeReasoningEffort(entry.DefaultEffort)
			if !slices.Contains(d.ReasoningLevels, d.DefaultReasoningEffort) {
				d.DefaultReasoningEffort = modelcatalog.PreferredReasoningEffort(d.ReasoningLevels)
			}
		}
	}
	return d
}
