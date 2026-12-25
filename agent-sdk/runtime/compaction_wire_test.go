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
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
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
		{"codex-oauth", "chatgpt", "https://api.openai.com/v1", "gpt-6.2-sol", model.APIChatGPT, true, true},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, toolChoice           string
				output                     *model.OutputSpec
				completedAnswer, truncated bool
			}{
				{name: "tool choice absent"},
				{name: "tool choice auto", toolChoice: `"auto"`, output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 768}},
				{name: "tool choice none and completed answer", toolChoice: `"none"`, completedAnswer: true},
				{name: "JSON", toolChoice: `"auto"`, output: &model.OutputSpec{Mode: model.OutputModeJSON, MaxOutputTokens: 768}},
				{name: "schema", toolChoice: `"auto"`, output: &model.OutputSpec{
					Mode: model.OutputModeSchema, MaxOutputTokens: 768,
					JSONSchema: map[string]any{"type": "object", "properties": map[string]any{"result": map[string]any{"type": "string"}}},
				}},
				{name: "small explicit budget completes", output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 16}},
				{name: "small explicit budget truncates", output: &model.OutputSpec{Mode: model.OutputModeText, MaxOutputTokens: 16}, truncated: true},
			} {
				if route.api == model.APIChatGPT && tc.output != nil {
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
							if route.api == model.APIChatGPT && req.Header.Get("session-id") != "fixture-session" {
								t.Error("ChatGPT OAuth session-id changed")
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
					if tc.completedAnswer {
						frozen.Messages = append(frozen.Messages, model.NewTextMessage(model.RoleAssistant, "final durable answer"))
						ctx = sdkctx.WithRequestMessageTail(ctx, 1)
					}
					instruction := syncCompactionPrompt
					if tc.completedAnswer {
						instruction = backgroundCompactionPrompt
					}
					text, err := modelCompactMarkdownInContext(ctx, llm, frozen, instruction)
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
					if tc.completedAnswer {
						tail++
					}
					if len(after) != len(before)+tail || !slices.EqualFunc(before, after[:len(before)], sameJSON) {
						t.Fatalf("input changed before the appended tail:\nordinary %s\nsummary %s", before, after)
					}
					if tc.completedAnswer && !bytes.Contains(after[len(before)], []byte(`"text":"final durable answer"`)) {
						t.Fatalf("completed answer missing: %s", after[len(before)])
					}
					prompt, _ := json.Marshal(instruction)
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
					if route.api != model.APIChatGPT {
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

func TestCompactionAnthropicHostedSearchTerminal(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, stop, text string
			wantErr          error
		}{
			{"completed", "end_turn", asyncFixtureSummary, nil},
			{"paused", "pause_turn", asyncFixtureSummary, errCompactionIncomplete},
			{"truncated", "max_tokens", asyncFixtureSummary, errCompactionTruncated},
			{"refused", "refusal", asyncFixtureSummary, errCompactionRefused},
			{"empty", "end_turn", "", errCompactionUnusableOutput},
			{"client proposal after server result", "tool_use", asyncFixtureSummary, errCompactionToolRequest},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var attempts int
				llm, err := providers.New(providers.Config{
					API: model.APIAnthropic, Provider: "anthropic", BaseURL: "https://provider.invalid", Model: "claude-fixture",
					Auth: providers.AuthConfig{Token: "fixture"},
					HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
						attempts++
						var body struct {
							Tools []struct{ Name, Type string }
						}
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						if len(body.Tools) != 3 || body.Tools[0].Name != web.SearchToolName || body.Tools[1].Name != "Other" ||
							body.Tools[2].Name != "web_search" || body.Tools[2].Type != "web_search_20250305" {
							t.Errorf("expected both client declarations and the explicit hosted search on the wire, got %+v", body.Tools)
						}
						return compactionAnthropicSearchResponse(req, stream, tc.stop, tc.text), nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				req := &model.Request{
					Stream:   stream,
					Messages: []model.Message{model.NewTextMessage(model.RoleUser, "preserve work")},
					Tools: []model.ToolSpec{
						model.NewFunctionToolSpec(web.SearchToolName, "client search", map[string]any{"type": "object"}),
						model.NewProviderExecutedToolSpec("anthropic", "web_search_20250305", nil),
						model.NewFunctionToolSpec("Other", "client function", map[string]any{"type": "object"}),
					},
				}
				text, err := modelCompactMarkdownInContext(t.Context(), llm, req, syncCompactionPrompt)
				if !errors.Is(err, tc.wantErr) || attempts != 1 {
					t.Fatalf("summary=%q error=%v (want %v), requests=%d (want one)", text, err, tc.wantErr, attempts)
				}
				if tc.wantErr == nil && text != normalizeCompactMarkdown(tc.text) {
					t.Fatalf("expected only the completed text in the checkpoint, got %q", text)
				}
				if tc.wantErr != nil && text != "" {
					t.Fatalf("unusable provider response produced checkpoint text %q", text)
				}
			})
		}
	}
}

func compactionAnthropicSearchResponse(req *http.Request, stream bool, stop, text string) *http.Response {
	const query = `{"query":"synthetic evidence"}`
	serverUse := `{"type":"server_tool_use","id":"srvtoolu_fixture","name":"web_search","input":%s}`
	const serverResult = `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_fixture","content":[{"type":"web_search_result","title":"Fixture","url":"https://example.test","encrypted_content":"fixture","page_age":"2026-01-01"}]}`
	clientUse := fmt.Sprintf(`{"type":"tool_use","id":"toolu_fixture","name":%q,"input":%s}`, web.SearchToolName, query)
	const message = `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-fixture","content":[%s],"stop_reason":%s,"usage":{"input_tokens":10,"output_tokens":5}}`

	blocks := []string{fmt.Sprintf(serverUse, query)}
	if stop != "pause_turn" {
		blocks = append(blocks, serverResult)
	}
	if text != "" {
		blocks = append(blocks, fmt.Sprintf(`{"type":"text","text":%q}`, text))
	}
	if stop == "tool_use" {
		blocks = append(blocks, clientUse)
	}
	if !stream {
		payload := fmt.Sprintf(message, strings.Join(blocks, ","), fmt.Sprintf("%q", stop))
		return providerCorrectnessResponse(req, http.StatusOK, "application/json", payload)
	}

	var payload strings.Builder
	event := func(kind, data string) {
		fmt.Fprintf(&payload, "event: %s\ndata: %s\n\n", kind, data)
	}
	event("message_start", fmt.Sprintf(`{"type":"message_start","message":%s}`, fmt.Sprintf(message, "", "null")))
	blocks[0] = fmt.Sprintf(serverUse, "{}")
	for i, block := range blocks {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, block))
		if i == 0 {
			event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, query))
		}
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
	}
	event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":5}}`, stop))
	event("message_stop", `{"type":"message_stop"}`)
	return providerCorrectnessResponse(req, http.StatusOK, "text/event-stream", payload.String())
}

func TestCompactionDoesNotDispatchNativeWebSearch(t *testing.T) {
	t.Parallel()
	store, active := newTestSessionService(t, "compact-search-proposal")
	appendTestEvent(t, store, active.SessionRef, userTextEvent("retain earlier work"))
	var mainRequests, searchRequests atomic.Int32
	llm, err := providers.New(providers.Config{
		API: model.APIAnthropic, Provider: "anthropic", BaseURL: "https://provider.invalid", Model: "claude-fixture",
		Auth: providers.AuthConfig{Token: "fixture"},
		HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
			var body struct {
				Tools    []struct{ Name, Type string }
				Messages []json.RawMessage
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			if len(body.Tools) != 1 {
				return nil, fmt.Errorf("expected exactly one search declaration, got %+v", body.Tools)
			}
			declaration := body.Tools[0]
			if declaration.Name == "web_search" && strings.HasPrefix(declaration.Type, "web_search_") {
				searchRequests.Add(1)
				return compactionAnthropicSearchResponse(req, false, "end_turn", "Fixture search answer"), nil
			}
			if declaration.Name != web.SearchToolName || strings.HasPrefix(declaration.Type, "web_search_") {
				return nil, fmt.Errorf("unexpected main search declaration %+v", declaration)
			}
			switch attempt := mainRequests.Add(1); attempt {
			case 1, 2:
				proposal := fmt.Sprintf(`{"id":"msg_call","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_client","name":%q,"input":{"query":"synthetic evidence"}}],"stop_reason":"tool_use"}`, web.SearchToolName)
				return providerCorrectnessResponse(req, http.StatusOK, "application/json", proposal), nil
			case 3:
				if len(body.Messages) == 0 || !bytes.Contains(body.Messages[len(body.Messages)-1], []byte("Fixture search answer")) {
					return nil, fmt.Errorf("provider did not receive the result of the dispatched WebSearch function: %s", body.Messages)
				}
				return providerCorrectnessResponse(req, http.StatusOK, "application/json",
					`{"id":"msg_done","type":"message","role":"assistant","content":[{"type":"text","text":"Ordinary turn finished."}],"stop_reason":"end_turn"}`), nil
			default:
				return nil, fmt.Errorf("unexpected main request %d", attempt)
			}
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatal(err)
	}
	spec := agent.AgentSpec{Model: llm, Tools: []tool.Tool{web.NewSearch()}}
	result, err := rt.Compact(t.Context(), CompactRequest{SessionRef: active.SessionRef, AgentSpec: spec})
	if !errors.Is(err, errCompactionToolRequest) || result.Compacted || mainRequests.Load() != 1 || searchRequests.Load() != 0 {
		t.Fatalf("compaction result=%+v error=%v, main requests=%d search requests=%d", result, err, mainRequests.Load(), searchRequests.Load())
	}
	run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, AgentSpec: spec, Input: "Run the fixture search."})
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Handle.WaitCompletion(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mainRequests.Load() != 3 || searchRequests.Load() != 1 {
		t.Fatalf("ordinary turn main requests=%d search requests=%d, want 3 and 1", mainRequests.Load(), searchRequests.Load())
	}
}

func TestCompactionAnthropicSkipsOneShotCacheBreakpointEndToEnd(t *testing.T) {
	t.Parallel()
	var captured []byte
	llm, err := providers.New(providers.Config{
		API: model.APIAnthropic, Provider: "anthropic", BaseURL: "https://provider.invalid", Model: "claude-sonnet-4-6",
		Auth: providers.AuthConfig{Token: "fixture"},
		HTTPClient: &http.Client{Transport: compactionTerminalTransport(func(req *http.Request) (*http.Response, error) {
			var readErr error
			captured, readErr = io.ReadAll(req.Body)
			if readErr != nil {
				return nil, readErr
			}
			return providerCorrectnessResponse(req, http.StatusOK, "application/json",
				fmt.Sprintf(`{"id":"msg_compact","type":"message","role":"assistant","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`, asyncFixtureSummary)), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	frozen := &model.Request{
		Instructions: []model.Part{model.NewTextPart("stable system prompt")},
		Tools:        []model.ToolSpec{model.NewFunctionToolSpec("lookup", "lookup", map[string]any{"type": "object"})},
		Messages: []model.Message{
			model.NewTextMessage(model.RoleUser, "first user input"),
			model.NewTextMessage(model.RoleAssistant, "assistant response"),
			model.NewTextMessage(model.RoleUser, "reusable tail boundary"),
		},
	}
	text, err := modelCompactMarkdownInContext(t.Context(), llm, frozen, backgroundCompactionPrompt)
	if err != nil || text == "" {
		t.Fatalf("compaction = %q, err = %v", text, err)
	}
	var wire struct {
		System   []map[string]any                     `json:"system"`
		Tools    []map[string]any                     `json:"tools"`
		Messages []struct{ Content []map[string]any } `json:"messages"`
	}
	if err := json.Unmarshal(captured, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 4 {
		t.Fatalf("wire messages = %d, want 4: %s", len(wire.Messages), captured)
	}
	if _, ok := wire.Messages[3].Content[0]["cache_control"]; ok {
		t.Fatalf("one-shot compaction prompt received cache_control: %s", captured)
	}
	if _, ok := wire.Messages[2].Content[0]["cache_control"]; !ok {
		t.Fatalf("reusable prefix boundary lost cache_control: %s", captured)
	}
	if _, ok := wire.System[0]["cache_control"]; !ok {
		t.Fatalf("system prefix lost cache_control: %s", captured)
	}
	if _, ok := wire.Tools[0]["cache_control"]; !ok {
		t.Fatalf("tools prefix lost cache_control: %s", captured)
	}
}
