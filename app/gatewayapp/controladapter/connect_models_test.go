package controladapter

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/controlprompt/connectwizard"
)

func accountFixture(ctx context.Context, req modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
	if req.Provider != "chatgpt" {
		return modelconfig.SelectableModels(ctx, req)
	}
	var rows []modelconfig.SelectableModel
	for _, name := range modelcatalog.ListRecommendedModels("chatgpt") {
		rows = append(rows, modelconfig.SelectableModel{Name: name})
	}
	return rows, nil
}

func TestConnectModelCompletionOmitsConnectedModelsOnSelectedEndpoint(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		configured ModelChoice
		provider   string
		model      string
		baseURL    string
		wantModel  bool
	}{
		{name: "default endpoint", configured: ModelChoice{Provider: "chatgpt", Model: "gpt-6-astra", BaseURL: modelconfig.ChatGPTOAuthBaseURL}},
		{name: "implicit default", configured: ModelChoice{Provider: "chatgpt", Model: "gpt-6-astra"}, baseURL: modelconfig.ChatGPTOAuthBaseURL},
		{name: "normalized identity", configured: ModelChoice{Provider: " CHATGPT ", Model: " GPT-6-ASTRA ", BaseURL: modelconfig.ChatGPTOAuthBaseURL + "/"}},
		{name: "other provider", configured: ModelChoice{Provider: "openai", Model: "gpt-6-astra", BaseURL: modelconfig.ChatGPTOAuthBaseURL}, wantModel: true},
		{name: "other endpoint", configured: ModelChoice{Provider: "chatgpt", Model: "gpt-6-astra", BaseURL: "https://proxy.example.test/v1"}, wantModel: true},
		{name: "ACP model", configured: ModelChoice{Backend: "acp", Provider: "chatgpt", Model: "gpt-6-astra"}, wantModel: true},
		{name: "maintained endpoint alias", provider: "deepseek", model: "deepseek-v4-pro", configured: ModelChoice{Provider: "deepseek", Model: "deepseek-v4-pro", BaseURL: "https://api.deepseek.com/v1"}},
		{name: "alias selected", provider: "deepseek", model: "deepseek-v4-pro", baseURL: "https://api.deepseek.com/v1", configured: ModelChoice{Provider: "deepseek", Model: "deepseek-v4-pro", BaseURL: "https://api.deepseek.com/anthropic"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{ConnectionModelsFn: accountFixture,
				ListChoicesFn: func(_ context.Context, ref session.SessionRef) ([]ModelChoice, error) {
					if ref.SessionID != "" {
						t.Fatalf("Connect catalog requested Session override %q", ref.SessionID)
					}
					return []ModelChoice{tt.configured}, nil
				},
			}}, "", "")
			state := connectwizard.ConnectWizardState{Provider: firstNonEmpty(tt.provider, "chatgpt"), BaseURL: tt.baseURL}
			modelName := firstNonEmpty(tt.model, "gpt-6-astra")
			models, err := driver.CompleteSlashArg(context.Background(), "connect-model:"+state.EncodeCompletionState(), modelName, 20)
			if err != nil {
				t.Fatal(err)
			}
			if got := slashCandidatesHaveValue(models, modelName); got != tt.wantModel {
				t.Fatalf("%s selectable = %v, want %v; candidates = %#v", modelName, got, tt.wantModel, models)
			}
		})
	}
}

func TestConnectModelCompletionRefreshesAfterConnectAndDisconnect(t *testing.T) {
	t.Parallel()

	const provider = "chatgpt"
	recommended := modelcatalog.ListRecommendedModels(provider)
	if len(recommended) < 4 {
		t.Fatal("test requires four subscription recommendations")
	}
	configured := []ModelChoice{{Provider: provider, Model: recommended[0]}}
	driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{ConnectionModelsFn: accountFixture,
		ListChoicesFn: func(context.Context, session.SessionRef) ([]ModelChoice, error) {
			return slices.Clone(configured), nil
		},
	}}, "", "")
	state := connectwizard.ConnectWizardState{Provider: "chatgpt"}
	command := "connect-model:" + state.EncodeCompletionState()
	assertFirst := func(want string) {
		t.Helper()
		models, err := driver.CompleteSlashArg(context.Background(), command, "", 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := slashCandidateValues(models); !slices.Equal(got, []string{want}) {
			t.Fatalf("limited model candidates = %#v, want %q", got, want)
		}
	}
	assertFirst(recommended[1])
	configured = append(configured, ModelChoice{Provider: provider, Model: recommended[1]})
	assertFirst(recommended[2])
	configured = append(configured, ModelChoice{Provider: provider, Model: recommended[2]})
	assertFirst(recommended[3])
	configured = configured[1:]
	assertFirst(recommended[0])
}

func TestConnectModelCompletionReportsConfiguredCatalogFailure(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("configured catalog unavailable")
	driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{ConnectionModelsFn: accountFixture,
		ListChoicesFn: func(context.Context, session.SessionRef) ([]ModelChoice, error) {
			return nil, wantErr
		},
	}}, "", "")
	state := connectwizard.ConnectWizardState{Provider: "chatgpt"}
	models, err := driver.CompleteSlashArg(context.Background(), "connect-model:"+state.EncodeCompletionState(), "", 20)
	if !errors.Is(err, wantErr) || len(models) != 0 {
		t.Fatalf("model candidates = %#v, error = %v; want catalog failure", models, err)
	}
}

func TestConnectModelCompletionDistinguishesLunaProtocols(t *testing.T) {
	const chat = "openai/gpt-6-luna"
	const base = "http://127.0.0.1:3425/v1"
	for _, tc := range []struct {
		connected ModelChoice
		want      string
	}{
		{ModelChoice{Provider: "magpie", BaseURL: base, Model: chat}, modelconfig.MagpieLunaDecisions},
		{ModelChoice{Provider: "magpie", BaseURL: base, Model: chat, EndpointID: "decisions", Judgment: true}, chat},
	} {
		driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{
			ListChoicesFn: func(context.Context, session.SessionRef) ([]ModelChoice, error) {
				return []ModelChoice{tc.connected}, nil
			},
			ConnectionModelsFn: func(context.Context, modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
				return []modelconfig.SelectableModel{{Name: chat}, {Name: modelconfig.MagpieLunaDecisions, Judgment: true}}, nil
			},
		}}, "", "")
		state := connectwizard.ConnectWizardState{Provider: "magpie", BaseURL: base}
		models, err := driver.CompleteSlashArg(t.Context(), "connect-models:"+state.EncodeCompletionState(), "", 20)
		if err != nil || !slices.Equal(slashCandidateValues(models), []string{tc.want}) {
			t.Fatalf("candidates=%+v error=%v", models, err)
		}
	}
}
