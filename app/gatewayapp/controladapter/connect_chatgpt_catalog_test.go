package controladapter

import (
	"context"
	"io"
	"net/http"

	"strconv"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/connectwizard"
)

func TestChatGPTConnectCompletionRequiresHost(t *testing.T) {
	driver := newHostAssembler(&runtimeDeps{}, "", "")
	state := connectwizard.ConnectWizardState{Provider: "chatgpt", Model: "gpt-6-luna"}
	for _, prefix := range []string{"connect-model:", "connect-models:", "connect-context:", "connect-maxout:"} {
		rows, err := driver.CompleteSlashArg(t.Context(), prefix+state.EncodeCompletionState(), "", 20)
		if err == nil || len(rows) > 0 {
			t.Fatalf("%s: %v %v", prefix, rows, err)
		}
	}
}

func TestOllamaCompletionOffersPositiveAdvancedDefaults(t *testing.T) {
	t.Parallel()
	driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{ConnectionModelsFn: func(ctx context.Context, req modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
		req.HTTPClient = &http.Client{Transport: connectCatalogRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"name":"installed"}]}`)), Header: make(http.Header)}, nil
		})}
		return modelconfig.SelectableModels(ctx, req)
	}}}, "", "")
	state := connectwizard.ConnectWizardState{Provider: "ollama", Model: "installed", BaseURL: "http://ollama.invalid"}
	for _, command := range []string{"connect-context:", "connect-maxout:"} {
		candidates, err := driver.CompleteSlashArg(t.Context(), command+state.EncodeCompletionState(), "", 10)
		if err != nil || len(candidates) != 1 {
			t.Fatalf("%s completion: %#v %v", command, candidates, err)
		}
		value, err := strconv.Atoi(candidates[0].Value)
		if err != nil || value <= 0 {
			t.Fatalf("%s default = %q", command, candidates[0].Value)
		}
	}
}

type connectCatalogRoundTripFunc func(*http.Request) (*http.Response, error)

func (f connectCatalogRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func slashCandidateValues(candidates []controlprompt.SlashArgCandidate) []string {
	values := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		values = append(values, candidate.Value)
	}
	return values
}

func slashCandidatesHaveValue(candidates []controlprompt.SlashArgCandidate, value string) bool {
	for _, candidate := range candidates {
		if candidate.Value == value {
			return true
		}
	}
	return false
}

func TestChatGPTUsesAccountLabelAndSlug(t *testing.T) {
	driver := newHostAssembler(&runtimeDeps{Model: ModelRuntimeDeps{
		ConnectionModelsFn: func(context.Context, modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
			return []modelconfig.SelectableModel{{Name: "gpt-6-luna", DisplayName: "Luna"}}, nil
		},
		ListChoicesFn: func(context.Context, session.SessionRef) ([]ModelChoice, error) {
			return []ModelChoice{{Provider: "chatgpt", Model: "other"}}, nil
		},
	}}, "", "")
	state := connectwizard.ConnectWizardState{Provider: "chatgpt"}
	rows, err := driver.CompleteSlashArg(t.Context(), "connect-model:"+state.EncodeCompletionState(), "", 10)
	if err != nil || len(rows) != 1 || rows[0].Display != "Luna" || rows[0].Value != "gpt-6-luna" {
		t.Fatalf("renewal choices: %+v %v", rows, err)
	}
}
