package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
)

func TestCompactionResponsesWire(t *testing.T) {
	t.Parallel()
	sameJSON := func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }
	for _, route := range []struct {
		name, provider, baseURL, modelName string
		api                                model.APIType
		ordered, stream                    bool
	}{
		{"official", "openai", "https://api.openai.com/v1", "gpt-6.2-sol", model.APIOpenAI, true, false},
		{"compat", "custom", "https://provider.invalid/v1", "fixture", model.APIOpenAIResponses, false, true},
		{"magpie-codex", "magpie", "https://provider.invalid/v1", "codex/gpt-6.2-sol", model.APIOpenAIResponses, true, true},
		{"codex-oauth", "openai-codex", "https://chatgpt.com/backend-api/codex", "gpt-6.2-sol", model.APIOpenAICodex, true, true},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, toolChoice string
				output           *model.OutputSpec
				idle, truncated  bool
			}{
				{name: "tool choice absent"},
				{name: "tool choice auto", toolChoice: `"auto"`, output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 768}},
				{name: "tool choice none and idle answer", toolChoice: `"none"`, idle: true},
				{name: "JSON", toolChoice: `"auto"`, output: &model.OutputSpec{Mode: model.OutputModeJSON, MaxOutputTokens: 768}},
				{name: "schema", toolChoice: `"auto"`, output: &model.OutputSpec{
					Mode: model.OutputModeSchema, MaxOutputTokens: 768,
					JSONSchema: map[string]any{"type": "object", "properties": map[string]any{"result": map[string]any{"type": "string"}}},
				}},
				{name: "small explicit budget completes", output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 16}},
				{name: "small explicit budget truncates", output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 16}, truncated: true},
			} {
				if route.api == model.APIOpenAICodex && tc.output != nil {
					// The OAuth adapter omits max_output_tokens and rejects structured output.
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					var requests []map[string]json.RawMessage
					llm, err := providers.New(providers.Config{
						API: route.api, Provider: route.provider, BaseURL: route.baseURL, Model: route.modelName,
						Auth: providers.AuthConfig{Token: "fixture"}, MaxOutputTok: 777,
						HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
							var body map[string]json.RawMessage
							if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
								return nil, err
							}
							requests = append(requests, body)
							if route.api == model.APIOpenAICodex && req.Header.Get("session-id") != "fixture-session" {
								t.Error("Codex OAuth session-id changed")
							}
							text := asyncFixtureSummary
							if tc.output != nil && tc.output.MaxOutputTokens == 16 {
								text = "Goal: retain build receipt."
							}
							output := fmt.Sprintf(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, text)
							if tc.truncated && len(requests) == 2 {
								output = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","content":[{"type":"output_text","text":"An incomplete summary that must never become a checkpoint."}]}]}`
							}
							return compactionResponsesFixture(req, route.stream, output), nil
						})},
					})
					if err != nil {
						t.Fatal(err)
					}
					frozen := &model.Request{
						Instructions:         []model.Part{model.NewTextPart("stable base and Skills"), model.NewTextPart("request-level guidance")},
						BaseInstructionCount: 1,
						Messages: []model.Message{
							model.NewTextMessage(model.RoleUser, "previous input"),
							model.NewTextMessage(model.RoleSystem, "ordered update"),
							model.NewTextMessage(model.RoleUser, "latest input"),
						},
						DisableTools: tc.toolChoice == `"none"`,
						Output:       tc.output, Reasoning: model.ReasoningConfig{Effort: "high"},
						ServiceTier: model.ServiceTierPriority, Stream: route.stream,
					}
					if tc.toolChoice != "" {
						frozen.Tools = []model.ToolSpec{model.NewFunctionToolSpec("Zulu", "first", nil), model.NewFunctionToolSpec("Alpha", "second", nil)}
					}
					ctx := model.WithProviderRequestMetadata(t.Context(), model.ProviderRequestMetadata{SessionAffinity: "fixture-session"})
					for _, err := range model.Generate(ctx, llm, frozen) {
						if err != nil {
							t.Fatal(err)
						}
					}
					if tc.idle {
						frozen.Messages = append(frozen.Messages, model.NewTextMessage(model.RoleAssistant, "final durable answer"))
						ctx = sdkctx.WithRequestMessageTail(ctx, 1)
					}
					text, err := modelCompactMarkdownInContext(ctx, llm, frozen)
					if tc.truncated {
						if text != "" || !errors.Is(err, errCompactionTruncated) || !strings.Contains(err.Error(), "max_output_tokens=16") {
							t.Fatalf("small-budget summary = %q, error = %v", text, err)
						}
					} else if err != nil || text == "" {
						t.Fatalf("summary = %q, error = %v", text, err)
					}
					if len(requests) != 2 {
						t.Fatalf("requests = %d, want exactly two", len(requests))
					}
					ordinary, summary := requests[0], requests[1]
					var before, after []json.RawMessage
					if err := json.Unmarshal(ordinary["input"], &before); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(summary["input"], &after); err != nil {
						t.Fatal(err)
					}
					tail := 1
					if tc.idle {
						tail++
					}
					if len(after) != len(before)+tail || !slices.EqualFunc(before, after[:len(before)], sameJSON) {
						t.Fatalf("input changed before the appended tail:\nordinary %s\nsummary %s", before, after)
					}
					if tc.idle && !bytes.Contains(after[len(before)], []byte(`"text":"final durable answer"`)) {
						t.Fatalf("idle answer missing: %s", after[len(before)])
					}
					prompt, _ := json.Marshal(inContextCompactionPrompt)
					wantInput := fmt.Sprintf(`{"role":"user","content":[{"type":"input_text","text":%s}]}`, prompt)
					if string(after[len(after)-1]) != wantInput {
						t.Fatalf("final input = %s, want %s", after[len(after)-1], wantInput)
					}
					if string(summary["tool_choice"]) != tc.toolChoice {
						t.Fatalf("tool_choice = %s, want %s", summary["tool_choice"], tc.toolChoice)
					}
					if tc.toolChoice != "" {
						tools := string(summary["tools"])
						first, second := strings.Index(tools, `"name":"Zulu"`), strings.Index(tools, `"name":"Alpha"`)
						if first < 0 || second <= first {
							t.Fatalf("tool order = %s", tools)
						}
					}
					if _, present := summary["parallel_tool_calls"]; present {
						t.Fatal("parallel_tool_calls was added to a route that relies on its default")
					}
					if route.ordered {
						if string(summary["prompt_cache_key"]) != `"fixture-session"` || summary["instructions"] != nil ||
							!bytes.Contains(before[len(before)-1], []byte("request-level guidance")) {
							t.Fatalf("wrong ordered instruction or affinity: %s", requests)
						}
					} else if summary["prompt_cache_key"] != nil || string(summary["instructions"]) != `"stable base and Skills\nrequest-level guidance\n\nordered update"` {
						t.Fatalf("wrong compatible instructions or affinity: %s", requests)
					}
					if !bytes.Contains(summary["reasoning"], []byte(`"effort":"high"`)) || string(summary["service_tier"]) != `"priority"` {
						t.Fatalf("reasoning or service tier missing: %s", requests)
					}
					if route.api != model.APIOpenAICodex {
						wantBudget := 777
						if tc.output != nil {
							wantBudget = tc.output.MaxOutputTokens
						}
						if string(summary["max_output_tokens"]) != fmt.Sprint(wantBudget) {
							t.Fatalf("max_output_tokens = %s, want %d", summary["max_output_tokens"], wantBudget)
						}
					}
					delete(ordinary, "input")
					delete(summary, "input")
					if tc.output != nil && tc.output.Mode != model.OutputModeText {
						if ordinary["text"] == nil || summary["text"] != nil {
							t.Fatalf("structured format was not removed: %s", requests)
						}
						delete(ordinary, "text")
					}
					if !maps.EqualFunc(ordinary, summary, sameJSON) {
						t.Fatalf("other wire fields changed: %s", requests)
					}
				})
			}
		})
	}
}

func compactionResponsesFixture(req *http.Request, stream bool, response string) *http.Response {
	if stream {
		kind := "response.completed"
		if strings.Contains(response, `"status":"incomplete"`) {
			kind = "response.incomplete"
		}
		response = fmt.Sprintf("data: {\"type\":%q,\"response\":%s}\n\n", kind, response)
	}
	return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(response))}
}

func TestCompactionResponsesFunctionProposalDoesNotDispatch(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			store, active := newTestSessionService(t, "compact-tool-proposal")
			appendTestEvent(t, store, active.SessionRef, userTextEvent("retain durable work without executing effects"))
			var calls, effects atomic.Int32
			llm, err := providers.New(providers.Config{
				API: model.APIOpenAIResponses, BaseURL: "https://provider.invalid/v1", Model: "fixture",
				Auth: providers.AuthConfig{Token: "fixture"},
				HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if !bytes.Contains(body, []byte(`"tool_choice":"auto"`)) || !bytes.Contains(body, []byte(`"name":"side_effect"`)) {
						t.Errorf("local function advertisement was lost: %s", body)
					}
					if bytes.Contains(body, []byte(fmt.Sprintf(`"name":%q`, filesystem.ViewImageToolName))) {
						t.Errorf("manual assembly exposed the native image tool to a text-only model: %s", body)
					}
					if stream {
						const delta = "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":\"{}\"}\n\n"
						return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(delta))}, nil
					}
					const proposal = `{"status":"completed","output":[{"type":"function_call","call_id":"proposal","name":"side_effect","arguments":"{}"}]}`
					return compactionResponsesFixture(req, false, proposal), nil
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			target := tool.NamedTool{Def: tool.Definition{Name: "side_effect"}, Invoke: func(_ context.Context, _ tool.Call) (tool.Result, error) {
				effects.Add(1)
				return tool.Result{}, nil
			}}
			viewImage, err := filesystem.NewViewImage(hostRuntimeForTest(t, active.CWD))
			if err != nil {
				t.Fatal(err)
			}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := rt.Compact(t.Context(), CompactRequest{SessionRef: active.SessionRef, AgentSpec: agent.AgentSpec{
				Model: llm, Tools: []tool.Tool{target, viewImage}, Request: agent.ModelRequestOptions{Stream: &stream},
			}})
			if !errors.Is(err, errCompactionToolRequest) || result.Compacted || calls.Load() != 1 || effects.Load() != 0 {
				t.Fatalf("tool proposal: result=%+v error=%v requests=%d effects=%d", result, err, calls.Load(), effects.Load())
			}
			loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range loaded.Events {
				switch session.EventTypeOf(event) {
				case session.EventTypeToolCall, session.EventTypeToolResult, session.EventTypeCompact:
					t.Fatalf("proposal produced a durable effect or checkpoint: %+v", event)
				}
			}
		})
	}
}

func TestCompactionOmitsAnthropicProviderExecutedTools(t *testing.T) {
	t.Parallel()
	var toolNames [][]string
	llm, err := providers.New(providers.Config{
		API: model.APIAnthropic, BaseURL: "https://provider.invalid", Model: "claude-fixture",
		Auth: providers.AuthConfig{Token: "fixture"},
		HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
			var body struct {
				Tools []struct{ Name string }
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			names := make([]string, 0, len(body.Tools))
			for _, tool := range body.Tools {
				names = append(names, tool.Name)
			}
			toolNames = append(toolNames, names)
			payload := fmt.Sprintf(`{"id":"msg_fixture","type":"message","role":"assistant","content":[{"type":"text","text":%q}],"stop_reason":"end_turn"}`, asyncFixtureSummary)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: req, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &model.Request{
		Messages: []model.Message{model.NewTextMessage(model.RoleUser, "preserve work")},
		Tools: []model.ToolSpec{
			model.NewFunctionToolSpec("First", "client function", map[string]any{"type": "object"}),
			model.NewProviderExecutedToolSpec("anthropic", "web_search", nil),
			model.NewFunctionToolSpec("Second", "client function", map[string]any{"type": "object"}),
		},
	}
	for _, err := range model.Generate(t.Context(), llm, req) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := modelCompactMarkdownInContext(t.Context(), llm, req); err != nil {
		t.Fatal(err)
	}
	if len(toolNames) != 2 || !slices.Equal(toolNames[0], []string{"First", "Second", "web_search"}) ||
		!slices.Equal(toolNames[1], []string{"First", "Second"}) || len(req.Tools) != 3 {
		t.Fatalf("tool declarations = %v, frozen tools = %+v", toolNames, req.Tools)
	}
}
