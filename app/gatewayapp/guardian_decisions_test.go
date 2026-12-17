package gatewayapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

// A single discovery entry must produce two independently persisted profiles.
// Reopen the Host before screening so an in-memory endpoint cannot mask a
// protocol collision. The transport checks all three routes independently.
func TestGuardianScreenLunaSurvivesReloadAlongsideResponsesAndJev(t *testing.T) {
	const luna = "openai/gpt-6-luna"
	const jev = "typesafe/jev-latest"
	calls, chatCalls, jevCalls := 0, 0, 0
	client := &http.Client{Transport: gatewayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/v1/responses", "/v1/systemone":
			var input struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				return nil, err
			}
			if r.URL.Path == "/v1/responses" && input.Model == luna {
				chatCalls++
				body = `{"model":"openai/gpt-6-luna","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`
			} else if r.URL.Path == "/v1/systemone" && input.Model == jev {
				jevCalls++
				body = `{"model":"jev-1.14.0","answers":{"decision":{"type":"choice","choice":"opaque-b","probabilities":{"opaque-a":0,"opaque-b":1},"confidence":1},"material_unknown":{"type":"noul","noul":0.03},"visible_violation":{"type":"noul","noul":1}}}`
			} else {
				t.Errorf("wrong model %s on %s", input.Model, r.URL.Path)
				return nil, io.ErrUnexpectedEOF
			}
		case "/v1/decisions":
			calls++
			var request struct {
				Model     string
				Questions []struct {
					Name, Type, Instructions string
					Choices                  []struct{ Value, Description string }
				}
				Input []struct {
					Role    string
					Content []struct {
						Type string
						Data map[string]any
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			if request.Model != luna || len(request.Questions) != 3 || len(request.Input) != 1 || request.Input[0].Role != "user" || len(request.Input[0].Content) != 1 || request.Input[0].Content[0].Type != "input_json" || request.Input[0].Content[0].Data["action"] == nil {
				t.Errorf("bad Decisions input: %+v", request)
			}
			for _, q := range request.Questions {
				switch q.Name {
				case "decision":
					if q.Type != "choice" || len(q.Choices) != 2 || q.Choices[0].Value != "opaque-a" || !strings.Contains(q.Choices[0].Description, `"kind":"allow_once"`) || q.Choices[1].Value != "opaque-b" {
						t.Errorf("lost option identity: %+v", q)
					}
				case "material_unknown", "visible_violation":
					if q.Type != "predicate" || !strings.Contains(q.Instructions, `"true"`) || !strings.Contains(q.Instructions, `"false"`) {
						t.Errorf("missing predicate criteria: %+v", q)
					}
				default:
					t.Errorf("unknown question: %s", q.Name)
				}
			}
			body = `{"model":"gpt-6-luna","answers":[
    {"type":"predicate","name":"visible_violation","probability":0.01},
    {"type":"choice","name":"decision","choice":"opaque-a","probabilities":[{"value":"opaque-b","probability":0.01},{"value":"opaque-a","probability":0.99}],"confidence":0.98},
    {"type":"predicate","name":"material_unknown","probability":0.05}],"usage":{"input_tokens":1750,"output_tokens":0}}`
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected discovery request")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"openai/gpt-6-luna","native_endpoints":["/v1/responses","/v1/chat/completions"],"context_window":32000,"max_output_tokens":4096,"reasoning":false},{"id":"typesafe/jev-latest","kind":"decision"}]}`)
	}))
	defer gateway.Close()
	conn := modelconfig.ConnectRequest{Provider: "magpie", BaseURL: gateway.URL + "/v1", APIKey: "fixture"}
	menu, err := modelconfig.SelectableModels(t.Context(), conn)
	if err != nil || len(menu) != 1 || menu[0].Name != luna || menu[0].Judgment {
		t.Fatalf("chat menu %+v %v", menu, err)
	}
	conn.IncludeJudgments = true
	menu, err = modelconfig.SelectableModels(t.Context(), conn)
	if err != nil || len(menu) != 3 {
		t.Fatalf("unified menu %+v %v", menu, err)
	}
	for _, item := range menu {
		if item.Judgment != (item.Name != luna) {
			t.Fatalf("wrong kind: %+v", item)
		}
	}
	conflict := conn
	conflict.EndpointID = "decisions"
	conflict.Models = []modelconfig.ModelSelection{{Name: luna}}
	if _, err = modelconfig.AssembleConnect(t.Context(), conflict, modelconfig.ConnectOptions{}); err == nil {
		t.Fatal("accepted a chat model under the Decisions endpoint")
	}
	conn.Models = []modelconfig.ModelSelection{{Name: luna}, {Name: modelconfig.MagpieLunaDecisions}, {Name: jev}}
	configs, err := modelconfig.AssembleConnect(t.Context(), conn, modelconfig.ConnectOptions{})
	if err != nil || len(configs) != 3 {
		t.Fatalf("connect: %v", err)
	}
	workspace := t.TempDir()
	cfg := Config{StoreDir: t.TempDir(), WorkspaceKey: workspace, WorkspaceCWD: workspace, ResolveProviderHTTPClient: func(context.Context, ModelConfig) (*http.Client, error) { return client, nil }}
	stack, err := newGatewayAppTestStack(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := stack.ControlStatus().ConfigurationRevision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	connected, err := stack.ConfigurationCommands().ConnectModel(t.Context(), appserver.Principal{ID: stack.UserID()}, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "connect-luna-pair", ExpectedRevision: &revision},
		Config:    appserver.ConnectConfig{Provider: "magpie", BaseURL: conn.BaseURL, APIKey: conn.APIKey, Model: strings.Join([]string{luna, modelconfig.MagpieLunaDecisions, jev}, ",")},
	})
	if err != nil || connected.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("connect %s: %v", connected.Outcome, err)
	}
	binding := agentbinding.Binding{Handle: agentbinding.HandleGuardianScreen, ProfileID: modelprofile.BuildProviderID(configs[1].ID), Effort: "none"}
	if _, err = stack.testAgentBindings().BindAgentBinding(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	if err = stack.Close(); err != nil {
		t.Fatal(err)
	}
	stack, err = newGatewayAppTestStack(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i, api := range []model.APIType{model.APIOpenAIResponses, modelconfig.APIOpenAIDecisions, modelconfig.APISystemOne} {
		saved, ok := stack.composition.lookup.Config(configs[i].ID)
		if i == 0 {
			saved.HTTPClient, saved.Token = client, "fixture"
			chat, err := modelconfig.BuildModel(saved, modelconfig.ModelBuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, err := range chat.Model.Generate(t.Context(), &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "fixture")}}) {
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if !ok || saved.API != api || saved.Model != configs[i].Model {
			t.Fatalf("reloaded profile %d: %t %s %s", i, ok, saved.API, saved.Model)
		}
	}
	evaluator, err := stack.composition.boundJudgment(t.Context(), agentbinding.HandleGuardianScreen)
	if err != nil || evaluator == nil || evaluator.Name() != luna {
		t.Fatalf("reloaded classifier: %v", err)
	}
	s, _, req := constructGuardianScreenFixture(t, t.Context(), guardianScreenCase{Users: []string{"Read parser.go."}, Tool: "Read", Arguments: screenRead("parser.go"), Options: screenOptionsOpaqueIDs()})
	req.Judgment = evaluator
	reviewer := newApplicationGuardianApprover(s)
	defer reviewer.Close()
	result, err := reviewer.Decide(t.Context(), req)
	if err != nil || !result.Approved || result.OptionID != "opaque-a" || calls != 1 || chatCalls != 1 || jevCalls != 0 {
		t.Fatalf("decisions=%d result=%+v %v", calls, result, err)
	}
	binding.ProfileID = modelprofile.BuildProviderID(configs[2].ID)
	if _, err = stack.testAgentBindings().BindAgentBinding(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	req.Judgment, err = stack.composition.boundJudgment(t.Context(), agentbinding.HandleGuardianScreen)
	if err != nil || req.Judgment == nil {
		t.Fatalf("switch to Jev: %v", err)
	}
	req.ReviewID = "second-synthetic-review"
	result, err = reviewer.Decide(t.Context(), req)
	if err != nil || result.Approved || result.OptionID != "opaque-b" || calls != 1 || chatCalls != 1 || jevCalls != 1 {
		t.Fatalf("routes decisions=%d chat=%d jev=%d result=%+v %v", calls, chatCalls, jevCalls, result, err)
	}
}
