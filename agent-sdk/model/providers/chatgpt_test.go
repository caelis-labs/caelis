package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

const chatgptTestPixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func TestChatGPTToolLoopPreservesEncryptedReasoning(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"lookup", "mcp__plugin__server__lookup"} {
		t.Run(name, func(t *testing.T) { checkChatGPTToolLoop(t, name) })
	}
}
func checkChatGPTToolLoop(t *testing.T, name string) {
	var mu sync.Mutex
	var bodies []map[string]any
	var requestCount atomic.Int32
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("path = %q, want /responses", r.URL.Path)
		}
		if got := r.Header.Get("originator"); got != "test-product" {
			t.Errorf("originator = %q, want test-product", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Errorf("Authorization = %q, want injected bearer", got)
		}
		if got := r.Header.Get("session-id"); got != "caelis-session-1" {
			t.Errorf("session-id = %q, want caelis-session-1", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if requestCount.Add(1) == 1 {
			writeChatGPTSSE(t, w,
				map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}}},
				map[string]any{"type": "response.reasoning_summary_text.delta", "item_id": "rs_1", "output_index": 0, "summary_index": 0, "delta": "checking"},
				map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"id": "rs_1", "type": "reasoning", "encrypted_content": "encrypted-state", "summary": []any{map[string]any{"type": "summary_text", "text": "checking"}}}},
				map[string]any{"type": "response.output_item.added", "output_index": 1, "item": map[string]any{"id": "fc_1", "type": "function_call", "call_id": "call_1", "name": name, "namespace": "caelis", "arguments": ""}},
				map[string]any{"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 1, "delta": "{\"query\":"},
				map[string]any{"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 1, "delta": "\"weather\"}"},
				map[string]any{"type": "response.output_item.done", "output_index": 1, "item": map[string]any{"id": "fc_1", "type": "function_call", "call_id": "call_1", "name": name, "namespace": "caelis"}},
				map[string]any{"type": "response.completed", "response": map[string]any{
					"model": "gpt-5.4", "status": "completed",
					"output": []any{
						map[string]any{"id": "rs_1", "type": "reasoning", "encrypted_content": "encrypted-state", "summary": []any{map[string]any{"type": "summary_text", "text": "checking"}}},
						map[string]any{"id": "fc_1", "type": "function_call", "call_id": "call_1", "name": name, "namespace": "caelis"},
					},
					"usage": map[string]any{"input_tokens": 20, "input_tokens_details": map[string]any{"cached_tokens": 5}, "output_tokens": 8, "output_tokens_details": map[string]any{"reasoning_tokens": 3}, "total_tokens": 28},
				}},
			)
			return
		}
		writeChatGPTSSE(t, w,
			map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "msg_2", "type": "message", "content": []any{}}},
			map[string]any{"type": "response.output_text.delta", "item_id": "msg_2", "output_index": 0, "delta": "sunny"},
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"id": "msg_2", "type": "message", "content": []any{map[string]any{"type": "output_text", "text": "sunny"}}}},
			map[string]any{"type": "response.completed", "response": map[string]any{
				"model":  "gpt-5.4",
				"status": "completed",
				"output": []any{
					map[string]any{"id": "msg_2", "type": "message", "content": []any{map[string]any{"type": "output_text", "text": "sunny"}}},
				},
				"usage": map[string]any{"input_tokens": 24, "output_tokens": 2, "total_tokens": 26},
			}},
		)
	}))
	defer server.Close()

	client := server.Client()
	client.Transport = chatGPTTestAuthTransport{base: client.Transport}
	llm, err := New(Config{
		Provider:   "chatgpt",
		API:        model.APIChatGPT,
		Model:      "gpt-5.4",
		BaseURL:    server.URL,
		HTTPClient: client,
		Headers:    map[string]string{"originator": "test-product"},
		Auth:       AuthConfig{Type: model.AuthOAuthToken},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	user := model.NewMessage(
		model.RoleUser,
		model.NewTextPart("check weather"),
		model.NewMediaPart(model.MediaModalityImage, model.MediaSource{Kind: model.MediaSourceInline, Data: chatgptTestPixelPNG}, "image/png", "pixel.png"),
	)
	toolSpec := model.NewFunctionToolSpec(name, "lookup weather", map[string]any{
		"type":       "object",
		"properties": map[string]any{"query": map[string]any{"type": "string"}},
		"required":   []string{"query"},
	})
	first, reasoningDelta, toolStarted, err := collectChatGPTTestResponse(llm, &model.Request{
		Instructions: []model.Part{model.NewTextPart("use tools")},
		Messages:     []model.Message{user},
		Tools:        []model.ToolSpec{toolSpec},
		Reasoning:    model.ReasoningConfig{Effort: "high"},
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("first Generate() error = %v", err)
	}
	if reasoningDelta != "checking" || !toolStarted {
		t.Fatalf("reasoning = %q, saw tool delta = %v", reasoningDelta, toolStarted)
	}
	assertFinishReasonReported(t, first)
	if first.FinishReason != model.FinishReasonToolCalls {
		t.Fatalf("FinishReason = %q, want tool_calls", first.FinishReason)
	}
	if first.Usage != (model.Usage{CacheReadAccounting: model.CacheReadIncluded, PromptTokens: 20, CachedInputTokens: 5, CachedInputTokensReported: true, CompletionTokens: 8, ReasoningTokens: 3, TotalTokens: 28}) {
		t.Fatalf("Usage = %+v", first.Usage)
	}
	reasoning := first.Message.ReasoningParts()
	if len(reasoning) != 1 || reasoning[0].Replay == nil || reasoning[0].Replay.Token != "encrypted-state" || reasoning[0].Replay.Kind != chatGPTReplayKind {
		t.Fatalf("reasoning = %#v, want encrypted replay", reasoning)
	}
	calls := first.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != name || calls[0].ID != "call_1" || calls[0].Args != "{\"query\":\"weather\"}" {
		t.Fatalf("tool calls = %#v", calls)
	}

	toolResult := model.NewMessage(model.RoleTool, model.NewToolResultJSONPart("call_1", name, map[string]any{"weather": "sunny"}, false))
	second, _, _, err := collectChatGPTTestResponse(llm, &model.Request{
		Messages: []model.Message{user, first.Message, toolResult},
		Tools:    []model.ToolSpec{toolSpec},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("second Generate() error = %v", err)
	}
	assertFinishReasonReported(t, second)
	if second.Message.TextContent() != "sunny" || second.FinishReason != model.FinishReasonStop {
		t.Fatalf("second response = %+v", second)
	}

	mu.Lock()
	gotBodies := append([]map[string]any(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 2 {
		t.Fatalf("request bodies = %d, want 2", len(gotBodies))
	}
	assertChatGPTFirstRequest(t, gotBodies[0], name)
	assertChatGPTReplayRequest(t, gotBodies[1], name)
}

func TestChatGPTTokenOnlyReasoningAndPrematureEOF(t *testing.T) {
	t.Parallel()

	accumulator := newOpenAIResponsesAccumulator(chatGPTReplayProvider)
	accumulator.applyItem(chatGPTOutputItem{ID: "rs_1", Type: "reasoning", EncryptedContent: "opaque"}, 0)
	accumulator.applyItem(chatGPTOutputItem{ID: "msg_1", Type: "message", Content: []chatGPTOutputContent{{Type: "output_text", Text: "done"}}}, 1)
	message, err := accumulator.message(false)
	if err != nil {
		t.Fatalf("message() error = %v", err)
	}
	reasoning := message.ReasoningParts()
	if len(reasoning) != 1 || reasoning[0].Visibility != model.ReasoningVisibilityTokenOnly || reasoning[0].Replay == nil || reasoning[0].Replay.Token != "opaque" {
		t.Fatalf("reasoning = %#v, want token-only replay", reasoning)
	}
	_, inputs, err := openAIResponsesInputs(nil, []model.Message{message}, chatGPTReplayProvider)
	if err != nil {
		t.Fatalf("openAIResponsesInputs() error = %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("len(inputs) = %d, want reasoning + assistant", len(inputs))
	}
	replay, ok := inputs[0].(chatGPTReasoningInput)
	if !ok || replay.EncryptedContent != "opaque" || len(replay.Summary) != 0 {
		t.Fatalf("replay input = %#v", inputs[0])
	}

	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeChatGPTSSE(t, w, map[string]any{"type": "response.output_text.delta", "item_id": "msg_1", "delta": "partial"})
	}))
	defer server.Close()
	llm := newChatGPT(Config{Provider: "chatgpt", Model: "gpt-test", BaseURL: server.URL, HTTPClient: server.Client()})
	_, _, _, err = collectChatGPTTestResponse(llm, &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")}, Stream: true})
	if err == nil || !strings.Contains(err.Error(), "ended before a terminal response") {
		t.Fatalf("Generate() error = %v, want premature EOF", err)
	}
}

func TestChatGPTToolStrategyPreservesCompatibleStrict(t *testing.T) {
	t.Parallel()

	spec := model.NewFunctionToolSpec("closed", "closed schema", map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"value": map[string]any{"type": "string"}},
		"required":             []string{"value"},
		"additionalProperties": false,
	})
	spec.Function.Strict = true
	open := model.NewFunctionToolSpec("open", "open schema", map[string]any{"type": "object", "additionalProperties": true})
	open.Function.Strict = true
	tools := chatGPTTools([]model.ToolSpec{spec, open}, chatGPTStrictFunctionTools)
	if len(tools) != 2 || !tools[0].Strict || tools[1].Strict {
		t.Fatalf("ChatGPT tools = %#v, want strict only for the closed schema", tools)
	}
}

func TestOpenAIResponsesInputsCarryViewImageToolResult(t *testing.T) {
	t.Parallel()

	assistant := model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{
		ID:   "call_image",
		Name: "ViewImage",
		Args: `{"path":"pixel.png"}`,
	}}, "")
	_, inputs, err := openAIResponsesInputs(nil, []model.Message{
		assistant,
		imageToolResultMessageForTest("call_image", "ViewImage"),
	}, chatGPTReplayProvider)
	if err != nil {
		t.Fatalf("openAIResponsesInputs() error = %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("Responses inputs = %#v, want function call and output", inputs)
	}
	output, ok := inputs[1].(chatGPTFunctionOutputInput)
	if !ok || output.Type != "function_call_output" || output.CallID != "call_image" {
		t.Fatalf("Responses function output = %#v", inputs[1])
	}
	content, ok := output.Output.([]any)
	if !ok || len(content) != 2 {
		t.Fatalf("Responses function output content = %#v", output.Output)
	}
	image, ok := content[1].(chatGPTInputImage)
	if !ok || image.Type != "input_image" || image.ImageURL != "data:image/png;base64,aW1n" {
		t.Fatalf("Responses function output image = %#v", content[1])
	}
}

func TestOpenAIResponsesToolOutputPreservesTextImageAndStructuredReceiptOrder(t *testing.T) {
	t.Parallel()
	assistant := model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{ID: "call-1", Name: "ApplicationLookup", Args: `{}`}}, "")
	result := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{
		ToolUseID: "call-1", Name: "ApplicationLookup", Content: []model.Part{
			model.NewTextPart("Evidence"),
			model.NewMediaPart(model.MediaModalityImage, model.MediaSource{Kind: model.MediaSourceInline, Data: "aW1n"}, "image/png", "evidence.png"),
			model.NewJSONPart(json.RawMessage(`{"outcome":"failed","structuredContent":{"reason":"not found"}}`)),
		},
	}})
	_, inputs, err := openAIResponsesInputs(nil, []model.Message{assistant, result}, chatGPTReplayProvider)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 2 {
		t.Fatalf("inputs = %#v", inputs)
	}
	output, ok := inputs[1].(chatGPTFunctionOutputInput)
	if !ok || output.CallID != "call-1" {
		t.Fatalf("function output = %#v", inputs[1])
	}
	parts, ok := output.Output.([]any)
	if !ok || len(parts) != 3 {
		t.Fatalf("function content = %#v", output.Output)
	}
	if first, ok := parts[0].(chatGPTInputText); !ok || first.Text != "Evidence" {
		t.Fatalf("first part = %#v", parts[0])
	}
	if image, ok := parts[1].(chatGPTInputImage); !ok || image.ImageURL != "data:image/png;base64,aW1n" {
		t.Fatalf("image part = %#v", parts[1])
	}
	if receipt, ok := parts[2].(chatGPTInputText); !ok || receipt.Text != `{"outcome":"failed","structuredContent":{"reason":"not found"}}` {
		t.Fatalf("receipt part = %#v", parts[2])
	}
}

func TestChatGPTOutputTextPreservesURLCitations(t *testing.T) {
	t.Parallel()

	accumulator := newOpenAIResponsesAccumulator(chatGPTReplayProvider)
	accumulator.applyItem(chatGPTOutputItem{
		ID:   "msg-cited",
		Type: "message",
		Content: []chatGPTOutputContent{{
			Type: "output_text",
			Text: "OpenAI docs",
			Annotations: []chatGPTURLAnnotation{{
				Type:       "url_citation",
				URL:        "https://developers.openai.com/api/docs/guides/tools-web-search",
				Title:      "Web search",
				StartIndex: 0,
				EndIndex:   len("OpenAI docs"),
			}},
		}},
	}, 0)
	message, err := accumulator.message(false)
	if err != nil {
		t.Fatalf("message() error = %v", err)
	}
	citations := message.TextContentCitations()
	if len(citations) != 1 || citations[0].Sources[0].URL != "https://developers.openai.com/api/docs/guides/tools-web-search" {
		t.Fatalf("citations = %#v", citations)
	}
}

func TestChatGPTErrorsAreClassified(t *testing.T) {
	t.Parallel()

	t.Run("http auth is terminal", func(t *testing.T) {
		var requests atomic.Int32
		server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
		}))
		defer server.Close()
		llm := newChatGPT(Config{Provider: "chatgpt", Model: "gpt-test", BaseURL: server.URL, HTTPClient: server.Client()})
		_, _, _, err := collectChatGPTTestResponse(llm, &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")}})
		if !errorcode.Is(err, errorcode.Unauthenticated) || model.IsRetryableLLMError(err) {
			t.Fatalf("error = %v code=%q retryable=%v", err, errorcode.CodeOf(err), model.IsRetryableLLMError(err))
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d, want 1", requests.Load())
		}
	})

	t.Run("stream context overflow", func(t *testing.T) {
		server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChatGPTSSE(t, w, map[string]any{"type": "response.failed", "response": map[string]any{"error": map[string]any{"code": "context_length_exceeded", "message": "context is too long"}}})
		}))
		defer server.Close()
		llm := newChatGPT(Config{Provider: "chatgpt", Model: "gpt-test", BaseURL: server.URL, HTTPClient: server.Client()})
		_, _, _, err := collectChatGPTTestResponse(llm, &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")}})
		if !model.IsContextOverflow(err) {
			t.Fatalf("error = %v, want context overflow", err)
		}
	})
}

func TestChatGPTFactoryRetriesTransientStreamFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		firstReply func(*testing.T, http.ResponseWriter)
	}{
		{
			name: "temporary HTTP rate limit",
			firstReply: func(_ *testing.T, w http.ResponseWriter) {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"code":"too_many_requests"}}`)
			},
		},
		{
			name: "provider failed without standard detail",
			firstReply: func(t *testing.T, w http.ResponseWriter) {
				writeChatGPTSSE(t, w, map[string]any{
					"type":     "response.failed",
					"response": map[string]any{"status": "failed", "error": nil},
					"error":    map[string]any{"type": "server_error", "message": "Upstream provider error"},
				})
			},
		},
		{
			name: "transient code overrides terminal type",
			firstReply: func(t *testing.T, w http.ResponseWriter) {
				writeChatGPTSSE(t, w, map[string]any{
					"type": "error",
					"error": map[string]any{
						"type":    "authentication_error",
						"code":    "auth_service_unavailable",
						"message": "Authentication service is unavailable",
					},
				})
			},
		},
		{
			name:       "stream closed before terminal",
			firstReply: func(*testing.T, http.ResponseWriter) {},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if requests.Add(1) == 1 {
					tt.firstReply(t, w)
					return
				}
				writeChatGPTSSE(t, w, map[string]any{
					"type": "response.completed",
					"response": map[string]any{
						"model":  "gpt-test",
						"status": "completed",
						"output": []any{map[string]any{
							"id":   "msg-recovered",
							"type": "message",
							"content": []any{map[string]any{
								"type": "output_text",
								"text": "recovered",
							}},
						}},
						"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
					},
				})
			}))
			defer server.Close()

			llm, err := New(Config{

				Provider:   "chatgpt",
				API:        model.APIChatGPT,
				Model:      "gpt-test",
				BaseURL:    server.URL,
				HTTPClient: server.Client(),
				Retry: model.RetryConfig{
					MaxRetries:          1,
					BaseDelay:           time.Nanosecond,
					MaxDelay:            time.Nanosecond,
					RateLimitMaxRetries: 1,
					RateLimitBaseDelay:  time.Nanosecond,
					RateLimitMaxDelay:   time.Nanosecond,
				},
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			response, _, _, err := collectChatGPTTestResponse(llm, &model.Request{
				Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")},
				Stream:   true,
			})
			if err != nil {
				t.Fatalf("Generate() error = %v, want retry to recover", err)
			}
			if got := response.Message.TextContent(); got != "recovered" {
				t.Errorf("response text = %q, want recovered", got)
			}
			if got := requests.Load(); got != 2 {
				t.Errorf("requests = %d, want failed attempt plus retry", got)
			}
		})
	}
}

func TestChatGPTFactoryDoesNotRetryPermanentStreamFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		event      map[string]any
		httpStatus int
		wantCode   errorcode.Code
	}{
		{
			name:       "HTTP plan usage exhausted",
			httpStatus: http.StatusTooManyRequests,
			event:      map[string]any{"error": map[string]any{"code": "subscription_sharing_usage_limit_exceeded", "type": "rate_limit_error"}},
			wantCode:   errorcode.ResourceExhausted,
		},
		{
			name:     "stream plan usage exhausted",
			event:    map[string]any{"type": "response.failed", "response": map[string]any{"error": map[string]any{"code": "subscription_sharing_usage_limit_exceeded"}}},
			wantCode: errorcode.ResourceExhausted,
		},
		{
			name: "invalid request",
			event: map[string]any{
				"type": "response.failed",
				"response": map[string]any{"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    "invalid_value",
					"message": "Invalid field",
				}},
			},
			wantCode: errorcode.InvalidArgument,
		},
		{
			name: "usage limit reached",
			event: map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    "usage_limit_reached",
					"message": "The usage limit has been reached",
				},
			},
			wantCode: errorcode.ResourceExhausted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if tt.httpStatus != 0 {
					w.WriteHeader(tt.httpStatus)
					_ = json.NewEncoder(w).Encode(tt.event)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeChatGPTSSE(t, w, tt.event)
			}))
			defer server.Close()

			llm, err := New(Config{

				Provider:   "chatgpt",
				API:        model.APIChatGPT,
				Model:      "gpt-test",
				BaseURL:    server.URL,
				HTTPClient: server.Client(),
				Retry: model.RetryConfig{
					MaxRetries:          2,
					BaseDelay:           time.Nanosecond,
					MaxDelay:            time.Nanosecond,
					RateLimitMaxRetries: 2,
					RateLimitBaseDelay:  time.Nanosecond,
					RateLimitMaxDelay:   time.Nanosecond,
				},
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			_, _, _, err = collectChatGPTTestResponse(llm, &model.Request{
				Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")},
				Stream:   true,
			})
			if !errorcode.Is(err, tt.wantCode) {
				t.Fatalf("Generate() error = %v, want code %q", err, tt.wantCode)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("requests = %d, want permanent failure without retry", got)
			}
		})
	}
}

func TestChatGPTFactoryRequiresInjectedOAuthClient(t *testing.T) {
	t.Parallel()

	if _, err := New(Config{API: model.APIChatGPT, Model: "gpt-test"}); err == nil || !strings.Contains(err.Error(), "authenticated http client") {
		t.Fatalf("New() error = %v", err)
	}
}

func TestChatGPTRequestAffinityBoundsLongSessionID(t *testing.T) {
	t.Parallel()

	if got := chatGPTRequestAffinity("caelis-session-1"); got != "caelis-session-1" {
		t.Fatalf("short key = %q, want unchanged session affinity", got)
	}

	longAffinity := strings.Repeat("s", 28) + "-approval-review-" + strings.Repeat("a", 64)
	if len(longAffinity) != 109 {
		t.Fatalf("test Guardian affinity length = %d, want reported failure length 109", len(longAffinity))
	}
	got := chatGPTRequestAffinity(longAffinity)
	if len(got) != chatGPTRequestAffinityMaxLength {
		t.Fatalf("long key length = %d, want %d", len(got), chatGPTRequestAffinityMaxLength)
	}
	if got != chatGPTRequestAffinity(longAffinity) {
		t.Fatal("long key is not stable")
	}
	if got == chatGPTRequestAffinity(longAffinity+"other-session") {
		t.Fatal("distinct long affinities share a prompt cache key")
	}
}

func TestChatGPTLongSessionAffinityIsBoundedOnWire(t *testing.T) {
	t.Parallel()

	longAffinity := strings.Repeat("s", 28) + "-approval-review-" + strings.Repeat("a", 64)
	wantAffinity := chatGPTRequestAffinity(longAffinity)
	var gotHeader string
	var gotPromptCache string
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("session-id")
		var body struct {
			PromptCache string `json:"prompt_cache_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		gotPromptCache = body.PromptCache
		w.Header().Set("Content-Type", "text/event-stream")
		writeChatGPTSSE(t, w, map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"model": "gpt-test", "status": "completed", "output": []any{},
			},
		})
	}))
	defer server.Close()

	llm := newChatGPT(Config{
		Provider:   "chatgpt",
		Model:      "gpt-test",
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	ctx := model.WithProviderRequestMetadata(context.Background(), model.ProviderRequestMetadata{SessionAffinity: longAffinity})
	for _, err := range llm.Generate(ctx, &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "review")}}) {
		if err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
	}
	if gotPromptCache != wantAffinity {
		t.Fatalf("prompt_cache_key = %q, want bounded affinity %q", gotPromptCache, wantAffinity)
	}
	if gotHeader != wantAffinity {
		t.Fatalf("session-id = %q, want bounded affinity %q", gotHeader, wantAffinity)
	}
}

type chatGPTTestAuthTransport struct {
	base http.RoundTripper
}

func (t chatGPTTestAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer access-token")
	return t.base.RoundTrip(clone)
}

func writeChatGPTSSE(t *testing.T, w io.Writer, events ...map[string]any) {
	t.Helper()
	for _, event := range events {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("marshal SSE event: %v", err)
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			t.Fatalf("write SSE event: %v", err)
		}
	}
}

func collectChatGPTTestResponse(llm model.LLM, req *model.Request) (*model.Response, string, bool, error) {
	var response *model.Response
	var reasoning strings.Builder
	var toolStarted bool
	ctx := model.WithProviderRequestMetadata(context.Background(), model.ProviderRequestMetadata{SessionAffinity: "caelis-session-1"})
	for event, err := range llm.Generate(ctx, req) {
		if err != nil {
			return nil, reasoning.String(), toolStarted, err
		}
		if event == nil {
			continue
		}
		if event.PartDelta != nil {
			switch event.PartDelta.Kind {
			case model.PartKindReasoning:
				reasoning.WriteString(event.PartDelta.TextDelta)
			case model.PartKindToolUse:
				toolStarted = true
			}
		}
		if event.Response != nil && event.TurnComplete {
			copy := *event.Response
			response = &copy
		}
	}
	if response == nil {
		return nil, reasoning.String(), toolStarted, errors.New("missing final response")
	}
	return response, reasoning.String(), toolStarted, nil
}

func assertChatGPTFirstRequest(t *testing.T, body map[string]any, name string) {
	t.Helper()
	if body["model"] != "gpt-5.4" || body["stream"] != true || body["store"] != false {
		t.Fatalf("request basics = %#v", body)
	}
	if _, ok := body["max_output_tokens"]; ok {
		t.Fatalf("request unexpectedly includes max_output_tokens: %#v", body)
	}
	if !reflect.DeepEqual(body["include"], []any{"reasoning.encrypted_content"}) {
		t.Fatalf("include = %#v", body["include"])
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v", body["tools"])
	}
	ns := tools[0].(map[string]any)
	if ns["type"] != "namespace" || ns["name"] != "caelis" {
		t.Fatalf("namespace=%v", ns)
	}
	tool := ns["tools"].([]any)[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != name {
		t.Fatalf("flattened tool = %#v", tool)
	}
	if _, nested := tool["function"]; nested {
		t.Fatalf("tool uses chat-completions shape: %#v", tool)
	}
	input, _ := body["input"].([]any)
	if body["instructions"] != "use tools" {
		t.Fatalf("instructions = %#v, want top-level ChatGPT instructions", body["instructions"])
	}
	if body["tool_choice"] != "auto" {
		t.Fatalf("tool_choice = %#v, want auto", body["tool_choice"])
	}
	if body["prompt_cache_key"] != "caelis-session-1" {
		t.Fatalf("prompt_cache_key = %#v, want session affinity", body["prompt_cache_key"])
	}
	if len(input) != 1 {
		t.Fatalf("input = %#v, want user only", input)
	}
	user, _ := input[0].(map[string]any)
	content, _ := user["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("user content = %#v", content)
	}
	image, _ := content[1].(map[string]any)
	if image["type"] != "input_image" || image["image_url"] != "data:image/png;base64,"+chatgptTestPixelPNG {
		t.Fatalf("image input = %#v", image)
	}
}

func assertChatGPTReplayRequest(t *testing.T, body map[string]any, name string) {
	t.Helper()
	input, _ := body["input"].([]any)
	types := make([]string, 0, len(input))
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if value, _ := item["type"].(string); value != "" {
			types = append(types, value)
		} else if role, _ := item["role"].(string); role != "" {
			types = append(types, role)
		}
	}
	if !reflect.DeepEqual(types, []string{"user", "reasoning", "function_call", "function_call_output"}) {
		t.Fatalf("input order = %#v, want user/reasoning/call/output", types)
	}
	reasoning, _ := input[1].(map[string]any)
	if reasoning["encrypted_content"] != "encrypted-state" {
		t.Fatalf("reasoning replay = %#v", reasoning)
	}
	call, _ := input[2].(map[string]any)
	output, _ := input[3].(map[string]any)
	if body["previous_response_id"] != nil || body["store"] != false || body["stream"] != true || call["namespace"] != "caelis" || call["name"] != name || call["call_id"] != "call_1" || output["call_id"] != "call_1" {
		t.Fatalf("tool replay = call %#v output %#v", call, output)
	}
}

func TestChatGPTRequestMapsPersistentReasoningEffort(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		effort string
		want   string
	}{
		{effort: "persistent", want: "disabled"},
		{effort: " high ", want: "high"},
		{effort: "", want: ""},
	} {
		t.Run(tt.effort, func(t *testing.T) {
			payload, err := (&chatGPTLLM{name: "gpt-6.3-astra"}).buildRequest(t.Context(), &model.Request{
				Messages:  []model.Message{model.NewTextMessage(model.RoleUser, "hi")},
				Reasoning: model.ReasoningConfig{Effort: tt.effort},
			})
			if err != nil {
				t.Fatalf("buildRequest() error = %v", err)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			var body struct {
				Reasoning struct {
					Effort string `json:"effort"`
				} `json:"reasoning"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if got := body.Reasoning.Effort; got != tt.want {
				t.Fatalf("reasoning.effort = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestChatGPTRequestSerializesPriorityServiceTier(t *testing.T) {
	t.Parallel()

	messages := []model.Message{model.NewTextMessage(model.RoleUser, "hi")}
	for _, tt := range []struct {
		name string
		tier model.ServiceTier
		omit bool
	}{
		{name: "priority", tier: model.ServiceTierPriority},
		{name: "omitted when unset", omit: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			payload, err := (&chatGPTLLM{name: "gpt-5.4"}).buildRequest(t.Context(), &model.Request{
				Messages:    messages,
				ServiceTier: tt.tier,
			})
			if err != nil {
				t.Fatalf("buildRequest() error = %v", err)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			got, ok := decoded["service_tier"]
			if tt.omit {
				if ok {
					t.Fatalf("service_tier = %#v, want omitted", got)
				}
				return
			}
			if !ok || got != "priority" {
				t.Fatalf("service_tier = %#v, %v, want priority", got, ok)
			}
		})
	}
}

func TestChatGPTRequestPreservesEmptyToolProperties(t *testing.T) {
	server := newProviderTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatGPTRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body.Tools) != 1 {
			t.Error("missing namespace")
			return
		}
		body.Tools = body.Tools[0].Tools
		if len(body.Tools) != 2 {
			t.Errorf("tools = %d, want 2", len(body.Tools))
		}
		for _, one := range body.Tools {
			if properties, ok := one.Parameters["properties"].(map[string]any); !ok || len(properties) != 0 {
				t.Errorf("%s properties = %#v, want empty object", one.Name, one.Parameters["properties"])
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeChatGPTSSE(t, w, map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_empty_tools", "status": "completed", "output": []any{}}})
	}))
	defer server.Close()
	llm := newChatGPT(Config{Provider: "chatgpt", Model: "gpt-test", BaseURL: server.URL, HTTPClient: server.Client()})
	req := &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleUser, "hello")}, Stream: true}
	for _, name := range []string{"ListThreads", "ReceiveMessages"} {
		req.Tools = append(req.Tools, model.NewFunctionToolSpec(name, "No arguments", map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}, "additionalProperties": false}))
	}
	_, _, _, err := collectChatGPTTestResponse(llm, model.CloneRequest(req))
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenAICompatStrictToolsPreserveEmptyProperties(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}, "additionalProperties": false}
	tools := fromKernelTools([]model.FunctionToolSpec{{Name: "no_args", Parameters: schema, Strict: true}}, true)
	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"properties":{}`) || !strings.Contains(string(raw), `"required":[]`) {
		t.Fatalf("empty properties changed on wire: %s", raw)
	}
}

func TestResponsesAudioInUserAndToolInputs(t *testing.T) {
	audio := model.NewMediaPart(model.MediaModalityAudio, model.MediaSource{Kind: model.MediaSourceInline, Data: "YWJj"}, "audio/wav", "clip.wav")
	assistant := model.MessageFromToolCalls(model.RoleAssistant, []model.ToolCall{{ID: "call", Name: "Listen", Args: "{}"}}, "")
	result := model.NewMessage(model.RoleTool, model.Part{Kind: model.PartKindToolResult, ToolResult: &model.ToolResultPart{ToolUseID: "call", Name: "Listen", Content: []model.Part{model.NewTextPart("clip"), audio}}})
	req := &model.Request{Messages: []model.Message{model.NewMessage(model.RoleUser, audio), assistant, result}}
	if !model.DeriveContentRequiredCapabilities(model.Capabilities{}, &model.Request{Messages: []model.Message{result}}).AudioInput {
		t.Fatal("nested audio not required")
	}
	if _, err := (&chatGPTLLM{}).buildRequest(t.Context(), req); err == nil {
		t.Fatal("ChatGPT preview accepted audio")
	}
	if llm, err := New(Config{
		Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6.3-astra",
		HTTPClient: &http.Client{}, AudioInput: true, ImageInput: true,
		Auth: AuthConfig{Type: model.AuthOAuthToken},
	}); err != nil {
		t.Fatal(err)
	} else if caps, ok := model.CapabilitiesOf(llm); !ok || caps.AudioInput || !caps.ImageInput {
		t.Fatalf("ChatGPT capabilities = %+v (ok=%v), want AudioInput=false and ImageInput=true", caps, ok)
	}
	gateway, err := (&openAIResponsesLLM{audioInput: true}).buildRequest(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(gateway.Input)
	if err != nil || strings.Count(string(raw), `"audio_url":"data:audio/wav;base64,YWJj"`) != 2 || strings.Count(string(raw), `"type":"input_audio"`) != 2 || strings.Contains(string(raw), "file_id") {
		t.Fatalf("audio request %s: %v", raw, err)
	}
	if _, err := (&openAIResponsesLLM{}).buildRequest(t.Context(), req); err == nil {
		t.Fatal("unconfigured endpoint accepted audio")
	}
	for _, src := range []model.MediaSource{{Kind: model.MediaSourceURL, URI: "https://example.invalid"}, {Kind: model.MediaSourceProviderFile, FileID: "file-x"}, {Kind: model.MediaSourceInline, Data: "invalid!"}} {
		audio.Media.Source = src
		if _, err := responsesMedia(audio, true); err == nil {
			t.Fatalf("accepted %#v", src)
		}
	}
}

func TestSupportsAudioInputMatchesBuiltProviderCapabilities(t *testing.T) {
	t.Parallel()
	for api := range supportedAPITypes {
		cfg := Config{
			Provider:   string(api),
			API:        api,
			Model:      "audio-probe",
			BaseURL:    "https://example.invalid/v1",
			HTTPClient: &http.Client{},
			AudioInput: true,
			Auth:       AuthConfig{Type: defaultAuthType(api), Token: "fixture-token"},
		}
		if cfg.Auth.Type == model.AuthNone {
			cfg.Auth.Token = ""
		}
		llm, err := New(cfg)
		if err != nil {
			t.Fatalf("New(%s) error = %v", api, err)
		}
		caps, declared := model.CapabilitiesOf(llm)
		if !declared {
			t.Fatalf("%s did not declare capabilities", api)
		}
		if want := SupportsAudioInput(api); caps.AudioInput != want {
			t.Errorf("%s AudioInput=%v, SupportsAudioInput=%v", api, caps.AudioInput, want)
		}
		cfg.AudioInput = false
		llmOff, err := New(cfg)
		if err != nil {
			t.Fatalf("New(%s, AudioInput=false) error = %v", api, err)
		}
		if capsOff, _ := model.CapabilitiesOf(llmOff); capsOff.AudioInput {
			t.Errorf("%s declared AudioInput=true when configured false", api)
		}
	}
}

func TestChatGPTUnknownModelUsesOnlyDeclaredCapabilities(t *testing.T) {
	llm := newChatGPT(Config{Model: "new-model", ReasoningMode: "none"})
	payload, err := llm.buildRequest(t.Context(), &model.Request{Messages: []model.Message{
		model.NewTextMessage(model.RoleSystem, "instructions"),
		model.NewTextMessage(model.RoleUser, "hello"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"system"`, `"reasoning"`, `"include"`, `"previous_response_id"`, `"max_output_tokens"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("unexpected %s in %s", field, raw)
		}
	}
	if !strings.Contains(string(raw), `"role":"developer"`) {
		t.Fatal(string(raw))
	}
}

func TestChatGPTSubscriptionToolRoundTrip(t *testing.T) {
	var requests []map[string]any
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Method != http.MethodPost || r.URL.String() != "https://api.openai.com/v1/responses" || r.Header.Get("Authorization") != "Bearer access-token" {
			return nil, errors.New("unexpected subscription request")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		requests = append(requests, body)
		item := map[string]any{"type": "function_call", "namespace": "caelis", "name": "get_marker", "arguments": "{}", "call_id": "call_1", "id": "fc_1", "status": "completed"}
		if len(requests) > 1 {
			item = map[string]any{"type": "message", "id": "msg", "content": []any{map[string]any{"type": "output_text", "text": "ok"}}}
		}
		var stream strings.Builder
		writeChatGPTSSE(t, &stream,
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
			map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{}}},
		)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream.String()))}, nil
	})
	client := &http.Client{Transport: chatGPTTestAuthTransport{base: transport}}
	llm, err := New(Config{Provider: "chatgpt", API: model.APIChatGPT, Model: "gpt-6-luna", HTTPClient: client, Auth: AuthConfig{Type: model.AuthOAuthToken}})
	if err != nil {
		t.Fatal(err)
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}, "additionalProperties": false}
	spec := model.NewFunctionToolSpec("get_marker", "Get marker", schema)
	spec.Function.Strict = true
	req := &model.Request{Messages: []model.Message{model.NewTextMessage(model.RoleSystem, "use tools"), model.NewTextMessage(model.RoleUser, "check")}, Tools: []model.ToolSpec{spec}}
	first, _, _, err := collectChatGPTTestResponse(llm, req)
	if err != nil {
		t.Fatal(err)
	}
	calls := first.Message.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name != "get_marker" {
		t.Fatalf("calls: %v", calls)
	}
	result := model.NewToolResultJSONPart(calls[0].ID, calls[0].Name, map[string]any{"marker": "ok"}, false)
	req.Messages = append(req.Messages, first.Message, model.NewMessage(model.RoleTool, result))
	second, _, _, err := collectChatGPTTestResponse(llm, req)
	if err != nil || second.Message.TextContent() != "ok" || len(requests) != 2 {
		t.Fatalf("tool continuation: %v, %v", second, err)
	}
	for _, body := range requests {
		if body["model"] != "gpt-6-luna" || body["store"] != false || body["stream"] != true {
			t.Fatalf("request: %v", body)
		}
		for _, key := range strings.Fields("background conversation max_output_tokens max_tool_calls metadata moderation multi_agent prompt prompt_cache_retention safety_identifier temperature top_logprobs top_p truncation user previous_response_id") {
			if _, ok := body[key]; ok {
				t.Errorf("unsupported field %s", key)
			}
		}
		ns := body["tools"].([]any)[0].(map[string]any)
		fn := ns["tools"].([]any)[0].(map[string]any)
		if ns["type"] != "namespace" || ns["name"] != "caelis" || ns["description"] == nil || ns["description"] == "" || fn["type"] != "function" || fn["name"] != "get_marker" || fn["strict"] != true || !reflect.DeepEqual(fn["parameters"], schema) {
			t.Fatalf("namespace: %v", ns)
		}
	}
	input := requests[0]["input"].([]any)
	next := requests[1]["input"].([]any)
	if len(input) != 2 || input[0].(map[string]any)["role"] != "developer" || input[1].(map[string]any)["role"] != "user" || len(next) != 4 || !reflect.DeepEqual(input, next[:2]) {
		t.Fatalf("history: %v -> %v", input, next)
	}
	call := next[2].(map[string]any)
	output := next[3].(map[string]any)
	if call["type"] != "function_call" || call["namespace"] != "caelis" || call["call_id"] != "call_1" || call["arguments"] != "{}" || output["type"] != "function_call_output" || output["call_id"] != "call_1" || output["output"] != `{"marker":"ok"}` {
		t.Fatalf("replay: %v", next)
	}
}
