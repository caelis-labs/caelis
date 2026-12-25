package runtime

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
)

func TestAsyncCompactionTailStripsStaleReasoningAcrossProtocols(t *testing.T) {
	t.Parallel()

	makeChatGPTReasoning := func(visible, token string) model.Part {
		part := model.NewReasoningPart(visible, model.ReasoningVisibilityVisible)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "chatgpt", Kind: "reasoning_encrypted_content", Token: token}
		return part
	}
	makeAnthropicThinking := func(visible, sig string) model.Part {
		part := model.NewReasoningPart(visible, model.ReasoningVisibilityVisible)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "anthropic", Kind: "thinking_signature", Token: sig}
		return part
	}
	makeAnthropicRedacted := func(data string) model.Part {
		part := model.NewReasoningPart("", model.ReasoningVisibilityRedacted)
		raw, _ := json.Marshal(map[string]string{"data": data})
		part.Reasoning.ProviderDetails = map[string]json.RawMessage{"anthropic": raw}
		return part
	}
	makeAnthropicServerUse := func(id string) model.Part {
		part := model.NewReasoningPart("", model.ReasoningVisibilityTokenOnly)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "anthropic", Kind: model.ReplayKindAnthropicServerToolUse}
		raw, _ := json.Marshal(map[string]any{"type": "server_tool_use", "id": id, "name": "web_search", "input": map[string]any{"query": "keep"}})
		part.Reasoning.ProviderDetails = map[string]json.RawMessage{"block": raw}
		return part
	}
	makeAnthropicServerResult := func(id string) model.Part {
		part := model.NewReasoningPart("", model.ReasoningVisibilityTokenOnly)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "anthropic", Kind: model.ReplayKindAnthropicWebSearchToolResult}
		raw, _ := json.Marshal(map[string]any{"type": "web_search_tool_result", "tool_use_id": id, "content": []map[string]any{{"type": "web_search_result", "title": "Doc", "url": "https://example.test", "encrypted_content": "srv-enc"}}})
		part.Reasoning.ProviderDetails = map[string]json.RawMessage{"block": raw}
		return part
	}
	geminiSig := func(raw string) string {
		return "b64:" + base64.StdEncoding.EncodeToString([]byte(raw))
	}
	makeGeminiServerCall := func(id, sig string) model.Part {
		part := model.NewReasoningPart("", model.ReasoningVisibilityTokenOnly)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "gemini", Kind: model.ReplayKindGeminiServerToolCall, Token: geminiSig(sig)}
		part.Reasoning.ProviderDetails = map[string]json.RawMessage{"part": json.RawMessage(`{"id":"` + id + `","call_type":"GOOGLE_SEARCH","args":{"query":"keep"}}`)}
		return part
	}
	makeGeminiServerResp := func(id string) model.Part {
		part := model.NewReasoningPart("", model.ReasoningVisibilityTokenOnly)
		part.Reasoning.Replay = &model.ReplayMeta{Provider: "gemini", Kind: model.ReplayKindGeminiServerToolResponse}
		part.Reasoning.ProviderDetails = map[string]json.RawMessage{"part": json.RawMessage(`{"id":"` + id + `","response":{"result":"ok"}}`)}
		return part
	}

	type protocolCase struct {
		name             string
		tailParts        []model.Part
		postParts        []model.Part
		wireCheck        func(t *testing.T, req *model.Request)
		wirePostCheck    func(t *testing.T, req *model.Request)
		wantStaleMarkers []string
		wantKeptMarkers  []string
		wantPostMarkers  []string
		requireToolSig   string
	}

	geminiTool := func(id, sig string) model.Part {
		part := model.NewToolUsePart(id, "work", []byte(`{}`))
		part.ToolUse.Replay = &model.ReplayMeta{Provider: "gemini", Token: geminiSig(sig)}
		return part
	}

	captureWire := func(t *testing.T, cfg providers.Config, req *model.Request) string {
		t.Helper()
		var body []byte
		cfg.HTTPClient = &http.Client{Transport: compactionTerminalTransport(func(r *http.Request) (*http.Response, error) {
			body, _ = io.ReadAll(r.Body)
			return nil, errors.New("stop after wire capture")
		})}
		llm, err := providers.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		cloned := model.CloneRequest(req)
		cloned.Stream = true
		var lastErr error
		for _, err := range model.Generate(t.Context(), llm, cloned) {
			if err != nil {
				lastErr = err
				break
			}
		}
		if len(body) == 0 {
			t.Fatalf("provider did not emit wire request: %v", lastErr)
		}
		return string(body)
	}

	cases := []protocolCase{
		{
			name: "chatgpt",
			tailParts: []model.Part{
				makeChatGPTReasoning("stale chatgpt plan", "enc-stale-chatgpt"),
				model.NewToolUsePart("second", "work", []byte(`{}`)),
			},
			postParts: []model.Part{
				makeChatGPTReasoning("fresh chatgpt plan", "enc-fresh-chatgpt"),
				model.NewToolUsePart("third", "work", []byte(`{}`)),
			},
			wantStaleMarkers: []string{"stale chatgpt plan", "enc-stale-chatgpt"},
			wantPostMarkers:  []string{"fresh chatgpt plan", "enc-fresh-chatgpt"},
			wireCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIChatGPT, Provider: "chatgpt", Model: "gpt-5.4",
					BaseURL: "https://provider.invalid/v1", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				if strings.Contains(wire, "enc-stale-chatgpt") || strings.Contains(wire, "stale chatgpt plan") || strings.Contains(wire, `"type":"reasoning"`) {
					t.Fatalf("chatgpt wire leaked stale tail reasoning: %s", wire)
				}
				if !strings.Contains(wire, `"call_id":"second"`) {
					t.Fatalf("chatgpt wire lost tail tool call: %s", wire)
				}
			},
			wirePostCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIChatGPT, Provider: "chatgpt", Model: "gpt-5.4",
					BaseURL: "https://provider.invalid/v1", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				if strings.Contains(wire, "enc-stale-chatgpt") || strings.Contains(wire, "stale chatgpt plan") {
					t.Fatalf("chatgpt post-adoption wire still leaked stale reasoning: %s", wire)
				}
				if !strings.Contains(wire, "enc-fresh-chatgpt") || !strings.Contains(wire, "fresh chatgpt plan") {
					t.Fatalf("chatgpt post-adoption wire dropped fresh post-checkpoint reasoning: %s", wire)
				}
			},
		},
		{
			name: "anthropic",
			tailParts: []model.Part{
				makeAnthropicThinking("stale claude thought", "sig-stale-anthropic"),
				makeAnthropicRedacted("redacted-stale-anthropic"),
				makeAnthropicServerUse("srvu_1"),
				makeAnthropicServerResult("srvu_1"),
				model.NewToolUsePart("second", "work", []byte(`{}`)),
			},
			postParts: []model.Part{
				makeAnthropicThinking("fresh claude thought", "sig-fresh-anthropic"),
				model.NewToolUsePart("third", "work", []byte(`{}`)),
			},
			wantStaleMarkers: []string{"stale claude thought", "sig-stale-anthropic", "redacted-stale-anthropic"},
			wantKeptMarkers:  []string{"srvu_1"},
			wantPostMarkers:  []string{"fresh claude thought", "sig-fresh-anthropic"},
			wireCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIAnthropic, Provider: "anthropic", Model: "claude-sonnet-4-6",
					BaseURL: "https://provider.invalid", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				if strings.Contains(wire, "stale claude thought") || strings.Contains(wire, "sig-stale-anthropic") || strings.Contains(wire, "redacted-stale-anthropic") {
					t.Fatalf("anthropic wire leaked stale thinking/signature: %s", wire)
				}
				if !strings.Contains(wire, `"id":"second"`) || !strings.Contains(wire, `"id":"srvu_1"`) {
					t.Fatalf("anthropic wire lost tail tool call or server tool replay: %s", wire)
				}
			},
			wirePostCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIAnthropic, Provider: "anthropic", Model: "claude-sonnet-4-6",
					BaseURL: "https://provider.invalid", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				if strings.Contains(wire, "sig-stale-anthropic") || strings.Contains(wire, "redacted-stale-anthropic") {
					t.Fatalf("anthropic post-adoption wire leaked stale thinking: %s", wire)
				}
				if !strings.Contains(wire, "fresh claude thought") || !strings.Contains(wire, "sig-fresh-anthropic") {
					t.Fatalf("anthropic post-adoption wire dropped fresh post-checkpoint thinking: %s", wire)
				}
			},
		},
		{
			name: "gemini",
			tailParts: []model.Part{
				model.NewReasoningPart("stale gemini thought", model.ReasoningVisibilityVisible),
				makeGeminiServerCall("gsrv_1", "sig-server-gemini"),
				makeGeminiServerResp("gsrv_1"),
				geminiTool("second", "sig-tool-second"),
			},
			postParts: []model.Part{
				model.NewReasoningPart("fresh gemini thought", model.ReasoningVisibilityVisible),
				geminiTool("third", "sig-tool-third"),
			},
			wantStaleMarkers: []string{"stale gemini thought"},
			wantKeptMarkers:  []string{"gsrv_1"},
			wantPostMarkers:  []string{"fresh gemini thought"},
			requireToolSig:   geminiSig("sig-tool-second"),
			wireCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIGemini, Provider: "gemini", Model: "gemini-2.5-pro",
					BaseURL: "https://provider.invalid/v1beta", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				if strings.Contains(wire, "stale gemini thought") {
					t.Fatalf("gemini wire leaked stale thought: %s", wire)
				}
				wantSig := base64.StdEncoding.EncodeToString([]byte("sig-tool-second"))
				wantServerSig := base64.StdEncoding.EncodeToString([]byte("sig-server-gemini"))
				if !strings.Contains(wire, `"id":"second"`) || !strings.Contains(wire, wantSig) || !strings.Contains(wire, wantServerSig) {
					t.Fatalf("gemini wire dropped required tool or server-tool thoughtSignature: %s", wire)
				}
			},
			wirePostCheck: func(t *testing.T, req *model.Request) {
				wire := captureWire(t, providers.Config{
					API: model.APIGemini, Provider: "gemini", Model: "gemini-2.5-pro",
					BaseURL: "https://provider.invalid/v1beta", Auth: providers.AuthConfig{Token: "fixture"},
				}, req)
				wantSecondSig := base64.StdEncoding.EncodeToString([]byte("sig-tool-second"))
				wantThirdSig := base64.StdEncoding.EncodeToString([]byte("sig-tool-third"))
				if !strings.Contains(wire, wantSecondSig) || !strings.Contains(wire, wantThirdSig) {
					t.Fatalf("gemini post-adoption wire lost tool signatures: %s", wire)
				}
			},
		},
		{
			name: "deepseek",
			tailParts: []model.Part{
				model.NewReasoningPart("stale deepseek thought", model.ReasoningVisibilityVisible),
				model.NewToolUsePart("second", "work", []byte(`{}`)),
			},
			postParts: []model.Part{
				model.NewReasoningPart("fresh deepseek thought", model.ReasoningVisibilityVisible),
				model.NewToolUsePart("third", "work", []byte(`{}`)),
			},
			wantStaleMarkers: []string{"stale deepseek thought"},
			wantPostMarkers:  []string{"fresh deepseek thought"},
			wireCheck: func(t *testing.T, req *model.Request) {
				for _, route := range []struct {
					label   string
					baseURL string
				}{
					{"openai-compat", "https://provider.invalid/v1"},
					{"anthropic-compat", "https://provider.invalid/anthropic"},
				} {
					wire := captureWire(t, providers.Config{
						API: model.APIDeepSeek, Provider: "deepseek", Model: "deepseek-flash",
						BaseURL: route.baseURL, Auth: providers.AuthConfig{Token: "fixture"},
					}, req)
					if strings.Contains(wire, "stale deepseek thought") {
						t.Fatalf("deepseek %s wire leaked stale reasoning: %s", route.label, wire)
					}
					if !strings.Contains(wire, `"second"`) {
						t.Fatalf("deepseek %s wire lost tail tool call: %s", route.label, wire)
					}
					if route.label == "openai-compat" && !strings.Contains(wire, `"reasoning_content":""`) {
						t.Fatalf("deepseek openai-compat wire must emit empty reasoning_content for stripped tool call: %s", wire)
					}
				}
			},
			wirePostCheck: func(t *testing.T, req *model.Request) {
				for _, route := range []struct {
					label   string
					baseURL string
				}{
					{"openai-compat", "https://provider.invalid/v1"},
					{"anthropic-compat", "https://provider.invalid/anthropic"},
				} {
					wire := captureWire(t, providers.Config{
						API: model.APIDeepSeek, Provider: "deepseek", Model: "deepseek-flash",
						BaseURL: route.baseURL, Auth: providers.AuthConfig{Token: "fixture"},
					}, req)
					if strings.Contains(wire, "stale deepseek thought") {
						t.Fatalf("deepseek %s post-adoption wire leaked stale reasoning: %s", route.label, wire)
					}
					if !strings.Contains(wire, "fresh deepseek thought") {
						t.Fatalf("deepseek %s post-adoption wire dropped fresh post-checkpoint reasoning: %s", route.label, wire)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newAsyncHarness(t, "")
			run := h.run(t)
			next := h.startCandidate(t)

			// Step 2 produces a tool call on the OLD prefix while async compaction
			// is still running, carrying protocol-specific reasoning and replay data.
			h.llm.responses <- snapshotResponse{response: &model.Response{
				Message:      model.Message{Role: model.RoleAssistant, Parts: tc.tailParts},
				TurnComplete: true,
				StepComplete: true,
			}}
			receiveSnapshotValue(t, h.secondTool)
			const steering = "tail steering input must survive"
			if err := run.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindConversation, Text: steering}); err != nil {
				t.Fatal(err)
			}
			h.completeCandidate(t, next.scope)
			close(h.releaseSecond)

			adoptedReq := receiveSnapshotValue(t, h.llm.foreground).request
			adoptedJSON := asyncMessagesText(adoptedReq.Messages)
			if !strings.Contains(adoptedJSON, "CONTEXT CHECKPOINT") || !strings.Contains(adoptedJSON, steering) {
				t.Fatalf("adopted request lost checkpoint or steering: %s", adoptedJSON)
			}
			for _, stale := range tc.wantStaleMarkers {
				if strings.Contains(adoptedJSON, stale) {
					t.Fatalf("adopted request retained stale pre-checkpoint tail reasoning %q: %s", stale, adoptedJSON)
				}
			}
			for _, kept := range tc.wantKeptMarkers {
				if !strings.Contains(adoptedJSON, kept) {
					t.Fatalf("adopted request dropped required server-tool marker %q: %s", kept, adoptedJSON)
				}
			}
			if tc.requireToolSig != "" && !strings.Contains(adoptedJSON, tc.requireToolSig) {
				t.Fatalf("adopted request dropped required tool signature %q: %s", tc.requireToolSig, adoptedJSON)
			}
			tc.wireCheck(t, adoptedReq)

			// Step 3 generates NEW reasoning AFTER checkpoint adoption; it must be kept.
			h.llm.responses <- snapshotResponse{response: &model.Response{
				Message:      model.Message{Role: model.RoleAssistant, Parts: tc.postParts},
				TurnComplete: true,
				StepComplete: true,
			}}
			postReq := receiveSnapshotValue(t, h.llm.foreground).request
			postJSON := asyncMessagesText(postReq.Messages)
			for _, stale := range tc.wantStaleMarkers {
				if strings.Contains(postJSON, stale) {
					t.Fatalf("post-adoption request still contained stale marker %q: %s", stale, postJSON)
				}
			}
			for _, fresh := range tc.wantPostMarkers {
				if !strings.Contains(postJSON, fresh) {
					t.Fatalf("post-adoption request dropped fresh reasoning %q: %s", fresh, postJSON)
				}
			}
			tc.wirePostCheck(t, postReq)

			h.llm.responses <- asyncTextResponse("complete", 500)
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}

			// Durable raw Session history must remain untouched (still has stale reasoning).
			reopened := newLogicalFileStore(t, sessionfile.Config{RootDir: h.root})
			loaded, err := reopened.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: h.active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			rawLoaded, _ := json.Marshal(loaded.Events)
			for _, stale := range tc.wantStaleMarkers {
				if !bytes.Contains(rawLoaded, []byte(stale)) {
					t.Fatalf("durable rollout history lost original reasoning %q", stale)
				}
			}

			// Reopening from disk must project identically to runtime-produced context.
			replayed, err := chat.ProjectMessages(h.ctx, loaded.Session, compact.PromptEventsFromLatestCompact(mainInvocationEvents(loaded.Events)))
			if err != nil {
				t.Fatal(err)
			}
			want := append(model.CloneMessages(postReq.Messages), model.NewTextMessage(model.RoleAssistant, "complete"))
			if !reflect.DeepEqual(replayed, want) {
				t.Fatalf("reopened replay diverged from runtime context:\ngot:  %#v\nwant: %#v", replayed, want)
			}
			// Also verify LoadInvocationSession matches full projection.
			cut, err := reopened.LoadInvocationSession(t.Context(), h.active.SessionRef)
			if err != nil {
				t.Fatal(err)
			}
			cutProjected, err := chat.ProjectMessages(h.ctx, cut.Session, compact.PromptEventsFromLatestCompact(mainInvocationEvents(cut.Events)))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cutProjected, replayed) {
				t.Fatalf("LoadInvocationSession replay diverged:\ngot:  %#v\nwant: %#v", cutProjected, replayed)
			}
		})
	}
}
