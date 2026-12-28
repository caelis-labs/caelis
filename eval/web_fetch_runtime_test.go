package eval

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/model/providers"
	"github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
)

// TestWebFetchModelVisibleOutputsAndErrors exercises real Runtime tool calls against
// local HTTP fixtures and inspects the exact serialized tool_result payloads sent on
// the model wire and persisted in durable session history.
func TestWebFetchModelVisibleOutputsAndErrors(t *testing.T) {
	ctx := t.Context()

	var docVersion atomic.Int32
	docVersion.Store(1)

	longDocsHTML := func(ver int32) string {
		var b strings.Builder
		b.WriteString(`<!doctype html><html><head><title>Gateway Reference</title><script>evil()</script></head><body>`)
		b.WriteString(`<aside class="sidebar"><nav><a href="side.html">SIDEBAR_NOISE</a></nav></aside><main>`)
		fmt.Fprintf(&b, `<h1 id="gateway-ref">Gateway Reference v%d</h1>`, ver)
		b.WriteString(`<p>See <a href="auth.html">Auth</a> and <a href="../v1/compat.html">Compat</a>.</p>`)
		b.WriteString(`<h2 id="schema-table">Parameters</h2>`)
		b.WriteString(`<table><thead><tr><th>Name</th><th>Type</th></tr></thead><tbody><tr><td><code>filter</code></td><td><code>Map&lt;string, Result&lt;T, E&gt;&gt;</code></td></tr></tbody></table>`)
		b.WriteString(`<pre><code class="language-go">func Parse(in string) (Result&lt;Token, error&gt;) {
    if in == "" {
        return Result&lt;Token, error&gt;{}
    }
    return ok(in)
}
</code></pre>`)
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&b, "<p>Section filler %02d with reference documentation prose to exceed excerpt budget.</p>\n", i)
		}
		b.WriteString(`<h2 id="late-symbol">Late Symbol</h2><p>Target declaration: <code>DeepLookupTarget&lt;V&gt;</code> is defined here.</p>`)
		b.WriteString(`</main></body></html>`)
		return b.String()
	}

	const (
		docsReqURL   = "http://docs.fixture/latest"
		docsFinalURL = "http://docs.fixture/api/v2/gateway.html"
		pdfURL       = "http://docs.fixture/spec.pdf"
		binaryURL    = "http://docs.fixture/mislabeled.txt"
		chunkedURL   = "http://docs.fixture/oversized"
	)

	webClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case docsReqURL:
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {docsFinalURL}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case docsFinalURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(longDocsHTML(docVersion.Load()))),
					Request:    req,
				}, nil
			case pdfURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/pdf"}},
					Body:       io.NopCloser(strings.NewReader("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n")),
					Request:    req,
				}, nil
			case binaryURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")),
					Request:    req,
				}, nil
			case chunkedURL:
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: -1,
					Header:        http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
					Body:          io.NopCloser(strings.NewReader(strings.Repeat("x", 16384))),
					Request:       req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    req,
				}, nil
			}
		}),
	}

	fetchTool, err := web.NewFetch(web.FetchConfig{
		Client:              webClient,
		AllowPrivateNetwork: true,
		MaxResponseBytes:    8192,
		DefaultMaxChars:     1200,
		MaxChars:            2400,
	})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	// Drive a realistic multi-step tool loop against a local Chat Completions fixture provider.
	capturedPayloads := map[string]map[string]any{}
	var pageCallIDs []string
	var firstNextCursor string
	var nextPageCursor string
	var findMatchCursor string
	phase := 0

	providerTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if phase > 0 {
			for callID, rawToolText := range chatCompletionsToolResultsOnWire(t, body) {
				if _, seen := capturedPayloads[callID]; seen {
					continue
				}
				var decoded map[string]any
				if err := json.Unmarshal([]byte(rawToolText), &decoded); err != nil {
					t.Fatalf("phase %d call %s model wire content is not valid JSON: %v\nraw=%s", phase, callID, err, rawToolText)
				}
				capturedPayloads[callID] = decoded
				if strings.HasPrefix(callID, "call_read_") {
					nextPageCursor, _ = decoded["next_cursor"].(string)
					if callID == "call_read_1" {
						firstNextCursor = nextPageCursor
					}
				}
				if callID == "call_find_hit" {
					if matches, ok := decoded["matches"].([]any); ok && len(matches) > 0 {
						findMatchCursor, _ = matches[0].(map[string]any)["cursor"].(string)
					}
				}
			}
		}

		var wire string
		switch phase {
		case 0:
			// URL-only default read.
			callID := "call_read_1"
			pageCallIDs = append(pageCallIDs, callID)
			wire = chatToolCallWire(callID, web.FetchToolName, map[string]any{"url": docsReqURL})
			phase = 1
		case 1:
			// Continue reading every remaining page via next_cursor until exhausted.
			if nextPageCursor != "" {
				callID := fmt.Sprintf("call_read_%d", len(pageCallIDs)+1)
				pageCallIDs = append(pageCallIDs, callID)
				wire = chatToolCallWire(callID, web.FetchToolName, map[string]any{"url": docsReqURL, "cursor": nextPageCursor})
			} else {
				// Remote document changes; reusing firstNextCursor must surface stale_revision.
				docVersion.Store(2)
				wire = chatToolCallWire("call_stale", web.FetchToolName, map[string]any{"url": docsReqURL, "cursor": firstNextCursor})
				phase = 2
			}
		case 2:
			wire = chatToolCallWire("call_find_hit", web.FetchToolName, map[string]any{"url": docsReqURL, "find": "DeepLookupTarget<V>"})
			phase = 3
		case 3:
			wire = chatToolCallWire("call_find_jump", web.FetchToolName, map[string]any{"url": docsReqURL, "cursor": findMatchCursor, "max_chars": 400})
			phase = 4
		case 4:
			wire = chatToolCallWire("call_find_miss", web.FetchToolName, map[string]any{"url": docsReqURL, "find": "MissingSymbolXYZ"})
			phase = 5
		case 5:
			wire = chatToolCallWire("call_pdf", web.FetchToolName, map[string]any{"url": pdfURL})
			phase = 6
		case 6:
			wire = chatToolCallWire("call_binary", web.FetchToolName, map[string]any{"url": binaryURL})
			phase = 7
		case 7:
			wire = chatToolCallWire("call_oversized", web.FetchToolName, map[string]any{"url": chunkedURL})
			phase = 8
		case 8:
			wire = `{"model":"fixture","choices":[{"message":{"role":"assistant","content":"verified"},"finish_reason":"stop"}]}`
			phase = 9
		default:
			return nil, fmt.Errorf("unexpected provider phase %d", phase)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(wire)),
			Request:    req,
		}, nil
	})

	llm, err := providers.New(providers.Config{
		Provider:   "openai",
		API:        model.APIOpenAICompatible,
		Model:      "fixture",
		BaseURL:    "https://provider.fixture/v1",
		Auth:       providers.AuthConfig{Type: model.AuthAPIKey, Token: "fixture"},
		HTTPClient: &http.Client{Transport: providerTransport},
		Retry:      model.RetryConfig{MaxRetries: 1, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond},
	})
	if err != nil {
		t.Fatalf("providers.New() error = %v", err)
	}

	store := sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir()})
	active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "fixture"})
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	rt, err := runtime.New(runtime.Config{Sessions: store, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatalf("runtime.New() error = %v", err)
	}
	run, err := rt.Run(ctx, agent.RunRequest{
		SessionRef: active.SessionRef,
		Input:      "Inspect gateway docs and edge cases",
		AgentSpec:  agent.AgentSpec{Name: "webfetch-fixture", Model: llm, Tools: []tool.Tool{fetchTool}},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := run.Handle.WaitCompletion(ctx); err != nil {
		t.Fatalf("WaitCompletion() error = %v", err)
	}

	// Verify model-visible output for step 1 (URL-only read).
	p1 := capturedPayloads["call_read_1"]
	c1, _ := p1["content"].(string)
	if p1["status"] != "completed" || p1["url"] != docsReqURL || p1["final_url"] != docsFinalURL {
		t.Fatalf("call_read_1 metadata = %#v", p1)
	}
	if truncated, _ := p1["truncated"].(bool); !truncated {
		t.Fatalf("call_read_1 expected truncated=true: %#v", p1)
	}
	for _, want := range []string{
		"| Name | Type |",
		"`Map<string, Result<T, E>>`",
		"    if in == \"\" {\n        return Result<Token, error>{}\n    }",
		"[Auth](http://docs.fixture/api/v2/auth.html)",
		"[Compat](http://docs.fixture/api/v1/compat.html)",
	} {
		if !strings.Contains(c1, want) {
			t.Fatalf("call_read_1 model content missing %q:\n%s", want, c1)
		}
	}
	if strings.Contains(c1, "SIDEBAR_NOISE") || strings.Contains(c1, "evil()") {
		t.Fatalf("call_read_1 leaked sidebar or script:\n%s", c1)
	}

	// Verify multi-page continuation reconstructs the complete document cleanly with no gaps.
	if len(pageCallIDs) < 3 {
		t.Fatalf("expected >= 3 continuation pages, got %d", len(pageCallIDs))
	}
	var stitched strings.Builder
	wantOffset := 0
	totalChars := int(p1["total_chars"].(float64))
	for _, id := range pageCallIDs {
		p := capturedPayloads[id]
		if got := int(p["offset"].(float64)); got != wantOffset {
			t.Fatalf("%s offset = %d, want %d", id, got, wantOffset)
		}
		chunk, _ := p["content"].(string)
		stitched.WriteString(chunk)
		wantOffset = int(p["end_offset"].(float64))
	}
	if wantOffset != totalChars || utf8.RuneCountInString(stitched.String()) != totalChars {
		t.Fatalf("stitched rune count = %d (end_offset=%d), want total_chars=%d", utf8.RuneCountInString(stitched.String()), wantOffset, totalChars)
	}
	if !strings.Contains(stitched.String(), "DeepLookupTarget<V>") {
		t.Fatalf("stitched continuation content missing late symbol")
	}

	// Verify stale revision reached the model as a typed error, not stitched text.
	pStale := capturedPayloads["call_stale"]
	if pStale["error_code"] != string(tool.ErrorCodeStaleRevision) {
		t.Fatalf("call_stale model payload = %#v, want error_code=stale_revision", pStale)
	}
	if _, hasContent := pStale["content"]; hasContent {
		t.Fatalf("call_stale unexpectedly included content: %#v", pStale)
	}

	// Verify find hit beyond first excerpt includes section anchor and jump cursor works.
	pHit := capturedPayloads["call_find_hit"]
	if found, _ := pHit["found"].(bool); !found {
		t.Fatalf("call_find_hit = %#v, want found=true", pHit)
	}
	hitMatches, _ := pHit["matches"].([]any)
	if len(hitMatches) != 1 || hitMatches[0].(map[string]any)["section_anchor"] != "late-symbol" {
		t.Fatalf("call_find_hit matches = %#v, want section_anchor=late-symbol", hitMatches)
	}
	pJump := capturedPayloads["call_find_jump"]
	if jumpContent, _ := pJump["content"].(string); !strings.Contains(jumpContent, "DeepLookupTarget<V>") {
		t.Fatalf("call_find_jump content = %q, want jumped symbol context", jumpContent)
	}

	// Verify explicit no-match.
	pMiss := capturedPayloads["call_find_miss"]
	if found, _ := pMiss["found"].(bool); found || pMiss["message"] == "" {
		t.Fatalf("call_find_miss = %#v, want found=false with message", pMiss)
	}

	// Verify PDF and mislabeled binary report unsupported without raw binary content.
	pPDF := capturedPayloads["call_pdf"]
	if pPDF["status"] != "unsupported" || pPDF["detected_type"] != "application/pdf" || pPDF["content"] != nil {
		t.Fatalf("call_pdf model payload = %#v", pPDF)
	}
	pBin := capturedPayloads["call_binary"]
	if pBin["status"] != "unsupported" || pBin["detected_type"] != "image/png" || pBin["content"] != nil {
		t.Fatalf("call_binary model payload = %#v", pBin)
	}

	// Verify oversized chunked stream surfaced clean typed error to the model.
	pOver := capturedPayloads["call_oversized"]
	if pOver["error_code"] != "resource_exhausted" {
		t.Fatalf("call_oversized error_code = %#v, want resource_exhausted: %#v", pOver["error_code"], pOver)
	}
	if errText, _ := pOver["error"].(string); !strings.Contains(errText, "response too large") {
		t.Fatalf("call_oversized model payload = %#v, want response too large error", pOver)
	}

	// Confirm durable file history matches the model-visible tool results.
	loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	persistedIDs := map[string]bool{}
	for _, ev := range loaded.Events {
		msg, ok := session.ModelMessageOf(ev)
		if !ok {
			continue
		}
		if tr := msg.ToolResponse(); tr != nil {
			persistedIDs[tr.ID] = true
		}
	}
	requiredIDs := append([]string{}, pageCallIDs...)
	requiredIDs = append(requiredIDs, "call_stale", "call_find_hit", "call_find_jump", "call_find_miss", "call_pdf", "call_binary", "call_oversized")
	for _, id := range requiredIDs {
		if !persistedIDs[id] {
			t.Fatalf("durable session history missing tool response %q", id)
		}
	}
}

func chatToolCallWire(callID string, toolName string, args map[string]any) string {
	argsJSON, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	payload := map[string]any{
		"model": "fixture",
		"choices": []map[string]any{
			{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{
							"id":   callID,
							"type": "function",
							"function": map[string]any{
								"name":      toolName,
								"arguments": string(argsJSON),
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func chatCompletionsToolResultsOnWire(t *testing.T, request []byte) map[string]string {
	t.Helper()
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			ToolCallID string          `json:"tool_call_id"`
			Content    json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(request, &wire); err != nil {
		t.Fatalf("decode wire request: %v", err)
	}
	out := make(map[string]string)
	for _, msg := range wire.Messages {
		if msg.Role != "tool" || msg.ToolCallID == "" {
			continue
		}
		var text string
		if err := json.Unmarshal(msg.Content, &text); err != nil {
			t.Fatalf("decode tool message %s content: %v", msg.ToolCallID, err)
		}
		out[msg.ToolCallID] = text
	}
	return out
}
