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
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/kernel"
)

const effortRejected = `{"error":{"code":"unsupported_value","param":"reasoning.effort"}}`

type guardianEffortTransport struct {
	efforts      []string
	models       []string
	thinking     string
	outputEffort string
	status       int
	failure      string
}

func (p *guardianEffortTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var body struct {
		Model        string
		Reasoning    struct{ Effort string }
		Thinking     struct{ Type string }
		OutputConfig struct{ Effort string } `json:"output_config"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	p.thinking = body.Thinking.Type
	p.outputEffort = body.OutputConfig.Effort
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

func guardianNativeResolver(t *testing.T, s *runtimeComposition, alias string) *kernel.AssemblyResolver {
	t.Helper()
	resolver, err := kernel.NewAssemblyResolver(kernel.AssemblyResolverConfig{
		Sessions:    guardianModelState{alias: alias, effort: "high"},
		ModelLookup: s.lookup, SessionApprovalModel: guardianSessionModel,
		ApprovalModelResolver: func(ctx context.Context, _ session.SessionRef) (model.LLM, bool, error) {
			return s.resolveGuardianAgentModel(ctx, 0)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resolver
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
	resolver := guardianNativeResolver(t, s, profiles[0].Backend.Provider.ModelConfigID)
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
			main, err := resolveModelFromConfig(t.Context(), ModelConfig{Provider: "openai", API: model.APIOpenAI, Model: "probe", Token: "synthetic", ReasoningMode: "effort", ReasoningLevels: tc.levels, ReasoningEffort: "high", HTTPClient: &http.Client{Transport: probe}}, 0, 0, nil, nil, nil, nil)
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
		{"chatgpt", "gpt-6-luna", model.APIChatGPT, "low", ""},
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
			main, err := resolveModelFromConfig(t.Context(), cfg, 0, 0, nil, nil, nil, nil)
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
			main, err := resolveModelFromConfig(t.Context(), cfg, 0, 0, nil, nil, nil, nil)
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

func TestGuardianDeepSeekConnectionEfforts(t *testing.T) {
	const alias = "deepseek/deepseek-flash"
	for _, tc := range []struct {
		name             string
		levels           []string
		thinking, effort string
	}{
		{"restricted", []string{"low", "high"}, "enabled", "low"},
		{"catalog", nil, "disabled", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			probe := &guardianEffortTransport{}
			stack, err := newGatewayAppTestStack(t, Config{
				StoreDir: t.TempDir(), WorkspaceCWD: t.TempDir(), UserID: "owner",
				ResolveProviderHTTPClient: func(context.Context, ModelConfig) (*http.Client, error) {
					return &http.Client{Transport: probe}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			s := &stack.composition
			owner := appserver.Principal{ID: stack.UserID()}
			revision, err := stack.ControlStatus().ConfigurationRevision(ctx)
			if err != nil {
				t.Fatal(err)
			}
			connected, err := stack.ConfigurationCommands().ConnectModel(ctx, owner, appserver.ConnectModelRequest{
				WriteBase: appserver.WriteBase{OperationID: "connect", ExpectedRevision: &revision},
				Config: appserver.ConnectConfig{
					Provider: "deepseek", Model: "deepseek-flash", APIKey: "SYNTHETIC_ONLY",
					ReasoningLevels: tc.levels, ReasoningEffort: "high",
				},
			})
			if err != nil || connected.Outcome != appserver.OutcomeCommitted {
				t.Fatal(connected, err)
			}
			cfg, err := s.lookup.ResolveConfig(alias)
			if err != nil || cfg.ReasoningMode != modelcatalog.ReasoningModeToggle || cfg.ReasoningEffort != "high" || tc.levels != nil && !slices.Equal(cfg.ReasoningLevels, tc.levels) {
				t.Fatalf("mode=%q levels=%v effort=%q err=%v", cfg.ReasoningMode, cfg.ReasoningLevels, cfg.ReasoningEffort, err)
			}
			created, err := stack.ControlClient().CreateSession(ctx, owner, appserver.CreateSessionRequest{
				WriteBase: appserver.WriteBase{OperationID: "create"},
				Profile: &sessionprofile.Profile{
					Version: "v1", ToolsVersion: "v1", Execution: "tools-only", Model: alias,
					Permissions: sessionprofile.Permissions{ApprovalMode: "auto-review"}, ReasoningEffort: "high",
				},
			})
			if err != nil || created.Outcome != appserver.OutcomeCommitted {
				t.Fatal(created, err)
			}
			app := activateSessionRuntime(t, stack, created.SessionID).instance
			check := func(path string, llm model.LLM, thinking, effort string) {
				t.Helper()
				// Stop at the serialized request with a terminal synthetic response.
				*probe = guardianEffortTransport{status: http.StatusForbidden}
				req := &model.Request{Stream: true, Reasoning: model.ReasoningConfig{Effort: cfg.ReasoningEffort}}
				var requestErr error
				for _, requestErr = range model.Generate(ctx, llm, req) {
				}
				if len(probe.models) == 0 {
					t.Fatalf("%s no request: %v", path, requestErr)
				}
				t.Logf("%s thinking.type=%q output_config.effort=%q", path, probe.thinking, probe.outputEffort)
				if !slices.Equal(probe.models, []string{"deepseek-flash"}) || probe.thinking != thinking || probe.outputEffort != effort || req.Reasoning.Effort != "high" {
					t.Errorf("%s models=%v thinking=%q output effort=%q main=%q", path, probe.models, probe.thinking, probe.outputEffort, req.Reasoning.Effort)
				}
			}
			native, err := guardianNativeResolver(t, s, alias).ResolveApprovalModel(ctx, session.SessionRef{SessionID: "native"})
			if err != nil {
				t.Fatal(err)
			}
			check("Session", native, tc.thinking, tc.effort)
			review, err := app.gateway.Resolver().ResolveApprovalModel(ctx, session.SessionRef{SessionID: created.SessionID})
			if err != nil {
				t.Fatal(err)
			}
			check("Application", review, tc.thinking, tc.effort)
			main, err := s.lookup.ResolveModel(ctx, alias, 0)
			if err != nil || main.ReasoningEffort != "high" {
				t.Fatalf("main effort=%q err=%v", main.ReasoningEffort, err)
			}
			check("Session main", main.Model, "enabled", "high")
			current, err := s.authorities.sessionProfiles.Configuration(ctx, app.revisions.binding.Scope, created.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			appMain, err := app.revisions.resolveProfileModel(ctx, current.Profile)
			if err != nil || appMain.ReasoningEffort != "high" {
				t.Fatalf("Application main effort=%q err=%v", appMain.ReasoningEffort, err)
			}
			check("Application main", appMain.Model, "enabled", "high")
		})
	}
}
