package modelconfig

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestChatGPTAccountCatalogAndAssembly(t *testing.T) {
	for _, provider := range []string{"codex", "openai-codex"} {
		if _, ok := LookupProvider(provider); ok {
			t.Fatal(provider)
		}
	}
	body := `{"models":[{"slug":"hidden","visibility":"hide"},{"slug":"new-model","display_name":"New","visibility":"list","context_window":500000,"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],"default_reasoning_level":"high","input_modalities":["image","text"]},{"slug":"gpt-6-luna","visibility":"list"},{"slug":"new-model","visibility":"list"}]}`
	client := &http.Client{Transport: modelconfigRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != "https://api.openai.com/v1/models" {
			t.Fatal(r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	list := func(ctx context.Context) ([]SelectableModel, error) { return ChatGPTModels(ctx, client) }
	models, err := list(t.Context())
	if err != nil || len(models) != 2 || models[0].Name != "new-model" || models[0].DisplayName != "New" || models[1].Name != "gpt-6-luna" || len(models[1].Defaults.ReasoningLevels) == 0 {
		t.Fatalf("%+v %v", models, err)
	}
	req := ConnectRequest{Provider: "chatgpt", Models: []ModelSelection{{Name: "new-model"}}}
	opts := ConnectOptions{Authenticate: func(context.Context, AuthenticateRequest) error { return nil }, ChatGPTModels: list}
	configs, err := AssembleConnect(t.Context(), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	c := configs[0]
	if c.Model != "new-model" || c.ContextWindowTokens != 475000 || !slices.Equal(c.ReasoningLevels, []string{"low", "high"}) || c.ReasoningEffort != "high" || !ModelSupportsImages(c) {
		t.Fatalf("%+v", c)
	}
	req.Models[0].ReasoningEffort = "xhigh"
	if _, err = AssembleConnect(t.Context(), req, opts); err == nil {
		t.Fatal("accepted unsupported effort")
	}
	req.Models[0].ReasoningEffort = ""
	for _, name := range []string{"gpt-6-luna-variant", "gpt-5.7-new"} {
		d := chatGPTModel{}.defaults(name)
		if d.ImageInput == nil || *d.ImageInput || len(d.SpeedModes) > 0 || len(d.ReasoningLevels) > 0 || d.ReasoningMode != "none" {
			t.Fatalf("%s inherited capabilities: %+v", name, d)
		}
	}
	body = `{"models":[{"slug":"other","visibility":"list"}]}`
	if _, err = AssembleConnect(t.Context(), req, opts); err == nil {
		t.Fatal("stale account catalog accepted")
	}
}
