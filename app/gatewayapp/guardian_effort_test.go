package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/kernel"
)

const effortRejected = `{"error":{"code":"unsupported_value","param":"reasoning.effort"}}`

type guardianEffortTransport struct {
	efforts  []string
	models   []string
	thinking string
	status   int
	failure  string
}

func (p *guardianEffortTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var body struct {
		Model     string
		Reasoning struct{ Effort string }
		Thinking  struct{ Type string }
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	p.thinking = body.Thinking.Type
	p.models = append(p.models, body.Model)
	p.efforts = append(p.efforts, body.Reasoning.Effort)
	status, content := 200, `{"id":"fixture","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
	if p.status != 0 {
		status, content = p.status, p.failure
		if status < 0 {
			return nil, context.DeadlineExceeded
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(content)), Request: req}, nil
}

func TestGuardianSessionAndBindingWireEfforts(t *testing.T) {
	stack := newLocalStateTestHost(t)
	profiles, err := stack.connectTestModels([]ModelConfig{
		{Provider: "openai", API: model.APIOpenAI, Model: "session-luna", Token: "synthetic", ReasoningLevels: []string{"high", "medium", "low"}, DefaultReasoningEffort: "medium"},
		{Provider: "openai", API: model.APIOpenAI, Model: "specialist", Token: "synthetic", ReasoningLevels: []string{"high", "none", "medium"}, DefaultReasoningEffort: "medium"},
	})
	if err != nil {
		t.Fatal(err)
	}
	probe := &guardianEffortTransport{}
	s := &stack.composition
	s.lookup.resolveTransportHTTPClient = func(context.Context, ModelConfig) (*http.Client, error) { return &http.Client{Transport: probe}, nil }
	resolver, err := kernel.NewAssemblyResolver(kernel.AssemblyResolverConfig{
		Sessions:    guardianModelState{alias: profiles[0].Backend.Provider.ModelConfigID, effort: "high"},
		ModelLookup: s.lookup, SessionApprovalModel: guardianSessionModel,
		ApprovalModelResolver: func(ctx context.Context, _ session.SessionRef) (model.LLM, bool, error) {
			return s.resolveGuardianAgentModel(ctx, 0)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ref := session.SessionRef{SessionID: "native"}
	generate := func(name string, status int, want ...string) {
		t.Helper()
		llm, err := resolver.ResolveApprovalModel(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		*probe = guardianEffortTransport{status: status, failure: effortRejected}
		var attempts []model.Invocation
		callCtx := model.WithInvocationObserver(ctx, func(in model.Invocation) { attempts = append(attempts, in) })
		request := &model.Request{Reasoning: model.ReasoningConfig{Effort: "medium"}}
		for _, err = range model.Generate(callCtx, llm, request) {
		}
		if (err != nil) != (status != 0) || !slices.Equal(probe.efforts, want) || len(attempts) != len(want) || request.Reasoning.Effort != "medium" {
			t.Fatalf("requests=%v attempts=%+v want=%v err=%v", probe.efforts, attempts, want, err)
		}
		for i, v := range probe.models {
			if v != name || attempts[i].ID == "" || i > 0 && attempts[i].ID == attempts[i-1].ID {
				t.Fatalf("models=%v attempts=%+v", probe.models, attempts)
			}
		}
		if status == 0 {
			status = http.StatusOK
		}
		t.Logf("%s HTTP %d: wire efforts %q receipts=%d", name, status, probe.efforts, len(attempts))
	}
	generate("session-luna", 0, "low")
	generate("session-luna", 400, "low", "high")
	for _, selection := range []struct{ explicit, want string }{{"", "none"}, {"high", "high"}} {
		_, err := stack.testAgentBindings().BindAgentBinding(ctx, agentbinding.Binding{Handle: agentbinding.HandleGuardian, ProfileID: profiles[1].ID, Effort: selection.explicit})
		if err != nil {
			t.Fatal(err)
		}
		doc, err := configstore.New(s.authorities.storeDir).Load()
		if err != nil {
			t.Fatal(err)
		}
		saved, ok := agentbinding.Lookup(doc.AgentBindings, agentbinding.HandleGuardian)
		if !ok || saved.ProfileID != profiles[1].ID || saved.Effort != selection.want {
			t.Fatalf("reopened binding=%+v", saved)
		}
		generate("specialist", 0, selection.want)
		generate("specialist", 400, selection.want)
	}
}

func TestGuardianOnlyFallsBackForUnsupportedEffort(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		payload string
		levels  []string
		want    string
	}{
		{"timeout", -1, "", []string{"none", "high"}, "none"},
		{"unavailable", 503, effortRejected, []string{"high", "low"}, "low"},
		{"forbidden", 403, effortRejected, []string{"high", "low"}, "low"},
		{"wrong parameter", 400, `{"error":{"code":"unsupported_value","param":"temperature"}}`, []string{"high", "low"}, "low"},
		{"ambiguous", 400, `{"error":{"message":"unsupported reasoning effort"}}`, []string{"high", "low"}, "low"},
		{"unknown levels", 0, "", []string{"adaptive", "custom"}, "high"},
		{"missing levels", 0, "", nil, "high"},
		{"same", 422, effortRejected, []string{"max", "high"}, "high"},
		{"minimal", 0, "", []string{"low", "minimal", "high"}, "minimal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &guardianEffortTransport{status: tc.status, failure: tc.payload}
			main, err := resolveModelFromConfig(t.Context(), ModelConfig{Provider: "openai", API: model.APIOpenAI, Model: "probe", Token: "synthetic", ReasoningMode: "effort", ReasoningLevels: tc.levels, ReasoningEffort: "high", HTTPClient: &http.Client{Transport: probe}}, 0, 0, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, err = range model.Generate(t.Context(), guardianSessionModel(main), &model.Request{}) {
			}
			if (err != nil) != (tc.status != 0) || !slices.Equal(probe.efforts, []string{tc.want}) || errors.Is(err, model.ErrUnsupportedReasoningEffort) != (tc.name == "same") {
				t.Fatalf("wire efforts=%v err=%v", probe.efforts, err)
			}
		})
	}
}

func TestGuardianCatalogWireEfforts(t *testing.T) {
	for _, tc := range []struct {
		provider, name   string
		api              model.APIType
		effort, thinking string
	}{
		{"openai-codex", "gpt-6-luna", model.APIOpenAICodex, "low", ""},
		{"deepseek", "deepseek-flash", model.APIDeepSeek, "", "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaults, err := modelconfig.ResolveModelDefaultsForEndpoint(tc.provider, "", tc.name)
			if err != nil {
				t.Fatal(err)
			}
			probe := &guardianEffortTransport{status: 403}
			cfg := ModelConfig{Provider: tc.provider, Model: tc.name, API: tc.api, Token: "synthetic", HTTPClient: &http.Client{Transport: probe},
				ReasoningEffort: "high", ReasoningLevels: defaults.ReasoningLevels, ReasoningMode: defaults.ReasoningMode}
			main, err := resolveModelFromConfig(t.Context(), cfg, 0, 0, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, err = range model.Generate(t.Context(), guardianSessionModel(main), &model.Request{}) {
			}
			if !slices.Equal(probe.efforts, []string{tc.effort}) || probe.thinking != tc.thinking || !slices.Equal(probe.models, []string{tc.name}) {
				t.Fatalf("efforts=%q thinking=%q models=%v err=%v", probe.efforts, probe.thinking, probe.models, err)
			}
			t.Logf("%s wire reasoning.effort=%q thinking.type=%q", tc.name, tc.effort, tc.thinking)
		})
	}
}

func TestGuardianStreamFallbackBeforeOutputOnly(t *testing.T) {
	const rejected = "data: " + `{"type":"response.failed","response":{"error":{"type":"invalid_request_error","code":"unsupported_value","param":"reasoning.effort"}}}` + "\n\n"
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	const denied = "data: " + `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"option_id\":\"reject_once\"}"}]}]}}` + "\n\n"
	for _, tc := range []struct {
		name, stream string
		want         []string
	}{
		{"explicit rejection", rejected, []string{"low", "high"}},
		{"partial", delta + rejected, []string{"low"}},
		{"denied", denied, []string{"low"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &guardianEffortTransport{status: 200, failure: tc.stream}
			cfg := ModelConfig{Provider: "openai", API: model.APIOpenAI, Model: "probe", Token: "synthetic", HTTPClient: &http.Client{Transport: probe},
				ReasoningMode: "effort", ReasoningLevels: []string{"high", "low"}, ReasoningEffort: "high"}
			main, err := resolveModelFromConfig(t.Context(), cfg, 0, 0, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, err = range model.Generate(t.Context(), guardianSessionModel(main), &model.Request{Stream: true}) {
			}
			if (err == nil) != (tc.name == "denied") || !slices.Equal(probe.efforts, tc.want) {
				t.Fatalf("efforts=%q err=%v", probe.efforts, err)
			}
		})
	}
}
