package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestFetchToolReturnsCleanMarkdown(t *testing.T) {
	t.Parallel()

	server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html>
<html><head><title>Ignored Browser Title</title><script>alert("secret")</script></head>
<body><nav>Navigation</nav><article><h1>Article Title</h1><p>Main body with <a href="/docs">docs</a>.</p></article></body></html>`)
	}))
	defer server.Close()

	fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	result, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, server.URL)),
	})
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	payload := resultPayload(t, result)
	if got := payload["status"]; got != "completed" {
		t.Fatalf("status = %#v, want completed", got)
	}
	content, _ := payload["content"].(string)
	if !strings.Contains(content, "Article Title") || !strings.Contains(content, "Main body") {
		t.Fatalf("content = %q, want readable article text", content)
	}
	if strings.Contains(content, "alert(") {
		t.Fatalf("content contains script: %q", content)
	}
	if !strings.Contains(content, server.URL+"/docs") {
		t.Fatalf("content = %q, want relative link converted to absolute URL", content)
	}
	if _, ok := payload["artifact_path"]; ok {
		t.Fatalf("artifact_path = %#v, WebFetch must not own result artifacts", payload["artifact_path"])
	}
}

func TestFetchToolRejectsPrivateNetworkByDefault(t *testing.T) {
	t.Parallel()

	fetch, err := NewFetch(FetchConfig{})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(`{"url":"http://127.0.0.1/"}`),
	})
	if err == nil {
		t.Fatal("Call() error = nil, want private network rejection")
	}
	if !strings.Contains(err.Error(), "private or local network") {
		t.Fatalf("Call() error = %v, want private network rejection", err)
	}
}

func TestFetchToolRejectsPrivateRedirectByDefault(t *testing.T) {
	t.Parallel()

	fetch, err := NewFetch(FetchConfig{})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	if fetch.client.CheckRedirect == nil {
		t.Fatal("CheckRedirect = nil, want private network guard")
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1/", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	err = fetch.client.CheckRedirect(req, nil)
	if err == nil {
		t.Fatal("CheckRedirect() error = nil, want private redirect rejection")
	}
	if !strings.Contains(err.Error(), "private or local network") {
		t.Fatalf("CheckRedirect() error = %v, want private network rejection", err)
	}
}

func TestFetchToolPreservesDefaultRedirectLimit(t *testing.T) {
	t.Parallel()

	fetch, err := NewFetch(FetchConfig{})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://8.8.8.8/", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	via := make([]*http.Request, 10)
	err = fetch.client.CheckRedirect(req, via)
	if err == nil {
		t.Fatal("CheckRedirect() error = nil, want default redirect cap")
	}
	if !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("CheckRedirect() error = %v, want default redirect cap", err)
	}
}

func TestFetchHTTPClientRejectsPrivateAddressAtDialTime(t *testing.T) {
	t.Parallel()

	client := fetchHTTPClient(FetchConfig{})
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.DialContext == nil {
		t.Fatalf("Transport = %T, want guarded *http.Transport with DialContext", client.Transport)
	}
	_, err := transport.DialContext(context.Background(), "tcp", "127.0.0.1:80")
	if err == nil {
		t.Fatal("DialContext() error = nil, want private address rejection")
	}
	if !strings.Contains(err.Error(), "private or local network") {
		t.Fatalf("DialContext() error = %v, want private network rejection", err)
	}
}

func TestFetchToolRejectsInvalidFormat(t *testing.T) {
	t.Parallel()

	fetch, err := NewFetch(FetchConfig{})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(`{"url":"https://example.com/","format":"pdf"}`),
	})
	if err == nil {
		t.Fatal("Call() error = nil, want invalid format rejection")
	}
	if !strings.Contains(err.Error(), "format must be one of") {
		t.Fatalf("Call() error = %v, want invalid format rejection", err)
	}
}

func TestFetchToolAppliesTimeoutToDNSPreflight(t *testing.T) {
	original := net.DefaultResolver
	var sawDeadline atomic.Bool
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if _, ok := ctx.Deadline(); ok {
				sawDeadline.Store(true)
			}
			return nil, errors.New("resolver stopped")
		},
	}
	t.Cleanup(func() {
		net.DefaultResolver = original
	})

	fetch, err := NewFetch(FetchConfig{})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(`{"url":"https://example.invalid/","timeout":1}`),
	})
	if err == nil {
		t.Fatal("Call() error = nil, want DNS error")
	}
	if !sawDeadline.Load() {
		t.Fatal("DNS preflight context had no deadline")
	}
}

func TestFetchToolBoundedContinuationReconstructsDocument(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		body     string
		maxChars int
	}{
		{
			name:     "long_multiline_ascii_default_budget",
			body:     strings.Repeat("line with technical details and symbols: Map<K, V> & Result<T, E>\n", 700),
			maxChars: 0, // use default
		},
		{
			name:     "multibyte_cjk_and_emoji_respects_json_budget",
			body:     strings.Repeat("中文接口说明🚀：返回 Result<T, Error> 状态与分页游标。\r\n", 900),
			maxChars: 12000,
		},
		{
			name:     "single_long_line_without_newlines",
			body:     strings.Repeat("日本語🚀<tag>&\"quote\"", 400),
			maxChars: 500,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			fetch, err := NewFetch(FetchConfig{
				Client:              server.Client(),
				AllowPrivateNetwork: true,
			})
			if err != nil {
				t.Fatalf("NewFetch() error = %v", err)
			}

			var reconstructed strings.Builder
			cursor := ""
			pages := 0
			wantTotalRunes := utf8.RuneCountInString(tc.body)
			expectedOffset := 0

			for {
				pages++
				if pages > 100 {
					t.Fatalf("exceeded maximum expected pages (%d)", pages)
				}
				args := map[string]any{"url": server.URL}
				if cursor != "" {
					args["cursor"] = cursor
				}
				if tc.maxChars > 0 {
					args["max_chars"] = tc.maxChars
				}
				rawArgs, err := json.Marshal(args)
				if err != nil {
					t.Fatalf("json.Marshal() error = %v", err)
				}
				result, err := fetch.Call(context.Background(), tool.Call{Input: rawArgs})
				if err != nil {
					t.Fatalf("page %d Call() error = %v", pages, err)
				}
				payload := resultPayload(t, result)
				if _, ok := payload["artifact_path"]; ok {
					t.Fatalf("artifact_path = %#v, WebFetch must not own result artifacts", payload["artifact_path"])
				}
				// Every bounded excerpt must fit comfortably inside the global model-visible truncation budget.
				if _, info := tool.TruncateMap(payload, tool.DefaultTruncationPolicy()); info.Truncated {
					t.Fatalf("page %d payload triggered global Runtime truncation: %#v", pages, info)
				}
				chunk, _ := payload["content"].(string)
				if !utf8.ValidString(chunk) {
					t.Fatalf("page %d produced invalid UTF-8", pages)
				}
				if got := int(payload["offset"].(float64)); got != expectedOffset {
					t.Fatalf("page %d offset = %d, want %d", pages, got, expectedOffset)
				}
				if got := int(payload["total_chars"].(float64)); got != wantTotalRunes {
					t.Fatalf("page %d total_chars = %d, want %d", pages, got, wantTotalRunes)
				}
				reconstructed.WriteString(chunk)
				expectedOffset = int(payload["end_offset"].(float64))

				hasMore, _ := payload["has_more"].(bool)
				truncated, _ := payload["truncated"].(bool)
				if hasMore != truncated {
					t.Fatalf("page %d has_more=%v != truncated=%v", pages, hasMore, truncated)
				}
				if !hasMore {
					if _, exists := payload["next_cursor"]; exists {
						t.Fatalf("final page unexpectedly included next_cursor: %#v", payload["next_cursor"])
					}
					break
				}
				nextCursor, _ := payload["next_cursor"].(string)
				if nextCursor == "" {
					t.Fatalf("page %d truncated without next_cursor", pages)
				}
				if nextOff := int(payload["next_offset"].(float64)); nextOff != expectedOffset {
					t.Fatalf("page %d next_offset = %d, want %d", pages, nextOff, expectedOffset)
				}
				cursor = nextCursor
			}

			if pages < 2 {
				t.Fatalf("pages = %d, want >= 2 to exercise continuation", pages)
			}
			if reconstructed.String() != tc.body {
				t.Fatalf("reconstructed length = %d, want %d (exact equality failed)", reconstructed.Len(), len(tc.body))
			}
		})
	}
}

func TestFetchToolDetectsContentChangeOnCursor(t *testing.T) {
	t.Parallel()

	var version atomic.Int32
	version.Store(1)
	var hits atomic.Int32

	server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if version.Load() == 1 {
			_, _ = fmt.Fprint(w, strings.Repeat("alpha-v1-line\n", 1500))
			return
		}
		_, _ = fmt.Fprint(w, "CHANGED HEADER\n"+strings.Repeat("alpha-v1-line\n", 1500))
	}))
	defer server.Close()

	fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	// Malformed cursor fails before any HTTP request is issued.
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"cursor":"not-a-cursor"}`, server.URL)),
	})
	var toolErr *tool.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != tool.ErrorCodeInvalidInput {
		t.Fatalf("invalid cursor error = %v, want invalid_input ToolError", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d after invalid cursor, want 0", hits.Load())
	}

	first, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"max_chars":500}`, server.URL)),
	})
	if err != nil {
		t.Fatalf("first Call() error = %v", err)
	}
	firstPayload := resultPayload(t, first)
	nextCursor, _ := firstPayload["next_cursor"].(string)
	if nextCursor == "" {
		t.Fatalf("first next_cursor is empty: %#v", firstPayload)
	}

	// Mutate remote content before continuation.
	version.Store(2)
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"cursor":%q,"max_chars":500}`, server.URL, nextCursor)),
	})
	toolErr = nil
	if !errors.As(err, &toolErr) || toolErr.Code != tool.ErrorCodeStaleRevision {
		t.Fatalf("changed content error = %v, want stale_revision ToolError", err)
	}
	if toolErr.Hint == "" {
		t.Fatalf("stale_revision error missing recovery hint: %#v", toolErr)
	}

	// Changing format while reusing an old cursor also fails cleanly instead of stitching formats.
	version.Store(1)
	_, err = fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":"text","cursor":%q}`, server.URL, nextCursor)),
	})
	toolErr = nil
	if !errors.As(err, &toolErr) || toolErr.Code != tool.ErrorCodeStaleRevision {
		t.Fatalf("format change cursor error = %v, want stale_revision ToolError", err)
	}
}

func TestFetchToolLiteralFindLocationsAnchorsAndPagination(t *testing.T) {
	t.Parallel()

	var docBuilder strings.Builder
	docBuilder.WriteString(`<!doctype html><html><head><title>API Reference</title></head><body><main>`)
	docBuilder.WriteString(`<h1 id="api-reference">API Reference</h1>`)
	docBuilder.WriteString(`<section id="overview"><h2>Overview</h2>`)
	for i := 0; i < 450; i++ {
		fmt.Fprintf(&docBuilder, "<p>Intro paragraph %d describing general request lifecycle and conventions.</p>\n", i)
	}
	docBuilder.WriteString(`</section>`)
	docBuilder.WriteString(`<section><h2 id="stream-events">Stream Events <a class="headerlink" href="#stream-events">#</a></h2>`)
	docBuilder.WriteString(`<pre><code class="language-python"># not a markdown heading
def stream():
    # literal symbol with regex metacharacters
    return Result&lt;StreamEvent, []byte&gt;("/v1/{id}/events")
</code></pre>`)
	docBuilder.WriteString(`<p>Call <code>Result&lt;StreamEvent, []byte&gt;</code> when decoding frames.</p></section>`)
	docBuilder.WriteString(`<section><h2 id="rate-limits">Rate Limits</h2>`)
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&docBuilder, "<p>Rule %02d: REPEATED_LIMIT_TOKEN applies to tier %d.</p>\n", i, i)
	}
	docBuilder.WriteString(`</section></main></body></html>`)
	htmlBody := docBuilder.String()

	requestedURL := "http://web-fetch.test/docs/latest"
	finalURL := "http://web-fetch.test/docs/v2/reference.html"
	client := &http.Client{
		Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == requestedURL {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {finalURL}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(htmlBody)),
				Request:    req,
			}, nil
		}),
	}

	fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	// 1. Find a literal symbol with regex metacharacters well beyond the first 12,000-char excerpt.
	res, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"Result<StreamEvent, []byte>"}`, requestedURL)),
	})
	if err != nil {
		t.Fatalf("find Call() error = %v", err)
	}
	payload := resultPayload(t, res)
	if payload["url"] != requestedURL || payload["final_url"] != finalURL {
		t.Fatalf("url/final_url = %v / %v, want %s / %s", payload["url"], payload["final_url"], requestedURL, finalURL)
	}
	if found, _ := payload["found"].(bool); !found {
		t.Fatalf("found = false, want true: %#v", payload)
	}
	if got := int(payload["total_matches"].(float64)); got != 2 {
		t.Fatalf("total_matches = %d, want 2", got)
	}
	matches, _ := payload["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("len(matches) = %d, want 2", len(matches))
	}
	firstMatch := matches[0].(map[string]any)
	if off := int(firstMatch["offset"].(float64)); off <= defaultMaxExcerptChars {
		t.Fatalf("first match offset = %d, expected beyond first excerpt (%d)", off, defaultMaxExcerptChars)
	}
	if got := firstMatch["section"]; got != "Stream Events" {
		t.Fatalf("section = %#v, want %q (code comment must not shadow heading)", got, "Stream Events")
	}
	if got := firstMatch["section_anchor"]; got != "stream-events" {
		t.Fatalf("section_anchor = %#v, want %q", got, "stream-events")
	}
	if got := firstMatch["section_url"]; got != finalURL+"#stream-events" {
		t.Fatalf("section_url = %#v, want %q", got, finalURL+"#stream-events")
	}
	if line := int(firstMatch["line"].(float64)); line <= 100 {
		t.Fatalf("line = %d, want > 100", line)
	}
	excerpt, _ := firstMatch["excerpt"].(string)
	if !strings.Contains(excerpt, "Result<StreamEvent, []byte>") {
		t.Fatalf("excerpt = %q, want matched literal symbol", excerpt)
	}

	// Follow the match cursor to read the full code example around the match.
	jumpCursor, _ := firstMatch["cursor"].(string)
	if jumpCursor == "" {
		t.Fatalf("match cursor is empty: %#v", firstMatch)
	}
	readRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"cursor":%q,"max_chars":800}`, requestedURL, jumpCursor)),
	})
	if err != nil {
		t.Fatalf("jump read Call() error = %v", err)
	}
	readPayload := resultPayload(t, readRes)
	readContent, _ := readPayload["content"].(string)
	if !strings.Contains(readContent, `return Result<StreamEvent, []byte>("/v1/{id}/events")`) {
		t.Fatalf("jump read content = %q, want full code line", readContent)
	}
	if readPayload["section_anchor"] != "stream-events" {
		t.Fatalf("jump read section_anchor = %#v, want stream-events", readPayload["section_anchor"])
	}

	// 2. Repeated matches paginate cleanly via cursor.
	rep1, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"REPEATED_LIMIT_TOKEN"}`, requestedURL)),
	})
	if err != nil {
		t.Fatalf("repeated find page 1 error = %v", err)
	}
	rep1Payload := resultPayload(t, rep1)
	if got := int(rep1Payload["total_matches"].(float64)); got != 14 {
		t.Fatalf("total_matches = %d, want 14", got)
	}
	if got := int(rep1Payload["match_count"].(float64)); got != 10 {
		t.Fatalf("page 1 match_count = %d, want 10", got)
	}
	if hasMore, _ := rep1Payload["has_more"].(bool); !hasMore {
		t.Fatalf("page 1 has_more = false, want true")
	}
	repNextCursor, _ := rep1Payload["next_cursor"].(string)
	if repNextCursor == "" {
		t.Fatalf("page 1 missing next_cursor")
	}

	rep2, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"REPEATED_LIMIT_TOKEN","cursor":%q}`, requestedURL, repNextCursor)),
	})
	if err != nil {
		t.Fatalf("repeated find page 2 error = %v", err)
	}
	rep2Payload := resultPayload(t, rep2)
	if got := int(rep2Payload["match_count"].(float64)); got != 4 {
		t.Fatalf("page 2 match_count = %d, want 4", got)
	}
	if hasMore, _ := rep2Payload["has_more"].(bool); hasMore {
		t.Fatalf("page 2 has_more = true, want false")
	}
	rep2Matches := rep2Payload["matches"].([]any)
	if got := int(rep2Matches[0].(map[string]any)["match_index"].(float64)); got != 11 {
		t.Fatalf("page 2 first match_index = %d, want 11", got)
	}
	if got := rep2Matches[0].(map[string]any)["section_anchor"]; got != "rate-limits" {
		t.Fatalf("page 2 section_anchor = %#v, want rate-limits", got)
	}

	// 3. Explicit no-match and case-mismatch hint.
	noMatch, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"CompletelyAbsentSymbol"}`, requestedURL)),
	})
	if err != nil {
		t.Fatalf("no-match find error = %v", err)
	}
	noMatchPayload := resultPayload(t, noMatch)
	if found, _ := noMatchPayload["found"].(bool); found {
		t.Fatalf("no-match found = true, want false")
	}
	if got := int(noMatchPayload["match_count"].(float64)); got != 0 {
		t.Fatalf("no-match match_count = %d, want 0", got)
	}
	if msg, _ := noMatchPayload["message"].(string); !strings.Contains(msg, "No literal matches") || !strings.Contains(msg, "full_page=true") {
		t.Fatalf("no-match message = %q, want explicit no-match and full_page guidance", msg)
	}

	caseMismatch, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"repeated_limit_token"}`, requestedURL)),
	})
	if err != nil {
		t.Fatalf("case-mismatch find error = %v", err)
	}
	casePayload := resultPayload(t, caseMismatch)
	if found, _ := casePayload["found"].(bool); found {
		t.Fatalf("case-mismatch found = true, want false for literal search")
	}
	if msg, _ := casePayload["message"].(string); !strings.Contains(msg, "case-insensitive") {
		t.Fatalf("case-mismatch message = %q, want case-insensitive hint", msg)
	}
}

func TestFetchToolFindJumpCursorOnSingleLongMinifiedJSONLine(t *testing.T) {
	t.Parallel()

	minified := `{"prefix":"` + strings.Repeat("z", 30000) + `","target":"MinifiedTargetSymbol","suffix":"end"}`
	server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, minified)
	}))
	defer server.Close()

	fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}
	findRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"find":"MinifiedTargetSymbol"}`, server.URL)),
	})
	if err != nil {
		t.Fatalf("find Call() error = %v", err)
	}
	matches := resultPayload(t, findRes)["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("len(matches) = %d, want 1", len(matches))
	}
	jumpCursor, _ := matches[0].(map[string]any)["cursor"].(string)
	readRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"cursor":%q,"max_chars":400}`, server.URL, jumpCursor)),
	})
	if err != nil {
		t.Fatalf("jump Call() error = %v", err)
	}
	readPayload := resultPayload(t, readRes)
	if content, _ := readPayload["content"].(string); !strings.Contains(content, `"target":"MinifiedTargetSymbol"`) {
		t.Fatalf("jump read on single minified line missed target symbol: offset=%v content=%q", readPayload["offset"], content)
	}
}

func TestFetchToolTechnicalDocsFidelityAndFullPage(t *testing.T) {
	t.Parallel()

	docsHTML := `<!doctype html>
<html>
<head>
  <title>Sessions API v2</title>
  <script>window.__secret = "should-never-appear";</script>
  <style>.sidebar { width: 240px; }</style>
</head>
<body>
  <aside class="sidebar">
    <nav>
      <h3>Sidebar Navigation</h3>
      <ul>
        <li><a href="sidebar-only.html">SidebarOnlyEntry</a></li>
      </ul>
    </nav>
  </aside>
  <main>
    <h1 id="sessions-api">Sessions API</h1>
    <p>See <a href="auth.html">Auth Guide</a>, <a href="../v1/legacy.html">Legacy v1</a>, <a href="/changelog">Changelog</a>, and <a href="#error-codes">Error Codes</a>.</p>
    <h2 id="parameters">Parameters</h2>
    <table>
      <thead>
        <tr><th>Field</th><th>Type</th><th>Description</th></tr>
      </thead>
      <tbody>
        <tr><td><code>session_id</code></td><td><code>string</code></td><td>Unique ID | required</td></tr>
        <tr><td><code>payload</code></td><td><code>Map&lt;string, Result&lt;T, E&gt;&gt;</code></td><td>Structured value</td></tr>
      </tbody>
    </table>
    <h2 id="example">Go Example</h2>
    <pre><code class="language-go">func Create[T any](ctx context.Context) (Result&lt;Session&lt;T&gt;, error&gt;) {
    if ctx.Err() != nil {
        return Result&lt;Session&lt;T&gt;, error&gt;{}
    }
    return fetch(ctx)
}
</code></pre>
    <p><a href="javascript:alert(1)">Unsafe Link</a></p>
  </main>
</body>
</html>`

	pageURL := "http://web-fetch.test/api/v2/sessions.html"
	client := &http.Client{
		Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(docsHTML)),
				Request:    req,
			}, nil
		}),
	}
	fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	// Default markdown view: omits sidebar, preserves table, indented code, escaped generics, and resolved relative links.
	mdRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, pageURL)),
	})
	if err != nil {
		t.Fatalf("markdown Call() error = %v", err)
	}
	mdPayload := resultPayload(t, mdRes)
	mdContent, _ := mdPayload["content"].(string)

	if strings.Contains(mdContent, "SidebarOnlyEntry") {
		t.Fatalf("default markdown unexpectedly included sidebar content:\n%s", mdContent)
	}
	if strings.Contains(mdContent, "should-never-appear") || strings.Contains(mdContent, "javascript:alert") {
		t.Fatalf("default markdown leaked script or unsafe URL:\n%s", mdContent)
	}
	for _, want := range []string{
		"| Field | Type | Description |",
		"| `session_id` | `string` | Unique ID \\| required |",
		"`Map<string, Result<T, E>>`",
		"```go\nfunc Create[T any](ctx context.Context) (Result<Session<T>, error>) {\n    if ctx.Err() != nil {\n        return Result<Session<T>, error>{}\n    }\n    return fetch(ctx)\n}\n```",
		"[Auth Guide](http://web-fetch.test/api/v2/auth.html)",
		"[Legacy v1](http://web-fetch.test/api/v1/legacy.html)",
		"[Changelog](http://web-fetch.test/changelog)",
		"[Error Codes](http://web-fetch.test/api/v2/sessions.html#error-codes)",
	} {
		if !strings.Contains(mdContent, want) {
			t.Fatalf("markdown missing expected content %q\nactual:\n%s", want, mdContent)
		}
	}

	// full_page=true bypasses article extraction and exposes sidebar content while still stripping scripts.
	fullRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"full_page":true}`, pageURL)),
	})
	if err != nil {
		t.Fatalf("full_page Call() error = %v", err)
	}
	fullContent, _ := resultPayload(t, fullRes)["content"].(string)
	if !strings.Contains(fullContent, "[SidebarOnlyEntry](http://web-fetch.test/api/v2/sidebar-only.html)") {
		t.Fatalf("full_page=true missing sidebar entry with resolved URL:\n%s", fullContent)
	}
	if strings.Contains(fullContent, "should-never-appear") {
		t.Fatalf("full_page=true leaked script content:\n%s", fullContent)
	}

	// format=text preserves code indentation and unescaped generics without HTML entities.
	textRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":"text"}`, pageURL)),
	})
	if err != nil {
		t.Fatalf("text Call() error = %v", err)
	}
	textContent, _ := resultPayload(t, textRes)["content"].(string)
	if !strings.Contains(textContent, "    if ctx.Err() != nil {\n        return Result<Session<T>, error>{}") {
		t.Fatalf("text format lost indentation or generics:\n%s", textContent)
	}
	if strings.Contains(textContent, "&lt;") || strings.Contains(textContent, "&gt;") {
		t.Fatalf("text format leaked HTML entities:\n%s", textContent)
	}

	// format=html returns sanitized HTML (scripts/javascript removed) and the tool schema documents it accurately.
	htmlRes, err := fetch.Call(context.Background(), tool.Call{
		Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":"html"}`, pageURL)),
	})
	if err != nil {
		t.Fatalf("html Call() error = %v", err)
	}
	htmlContent, _ := resultPayload(t, htmlRes)["content"].(string)
	if strings.Contains(htmlContent, "<script") || strings.Contains(htmlContent, "javascript:alert") {
		t.Fatalf("sanitized html leaked unsafe script/link:\n%s", htmlContent)
	}
	if !strings.Contains(htmlContent, `href="http://web-fetch.test/api/v2/auth.html"`) || !strings.Contains(htmlContent, `id="parameters"`) {
		t.Fatalf("sanitized html missing resolved link or section id:\n%s", htmlContent)
	}

	def := fetch.Definition()
	if !strings.Contains(strings.ToLower(def.Description), "sanitized html") {
		t.Fatalf("tool description should accurately describe sanitized HTML: %q", def.Description)
	}
}

func TestFetchToolPreservesStructuredJSONYAMLAndSource(t *testing.T) {
	t.Parallel()

	// Pad beyond 1024 ASCII bytes before UTF-8 characters to ensure decodeBody does not
	// mistakenly fall back to Windows-1252 when no charset parameter is declared.
	asciiPadding := strings.Repeat("a", 1200)
	cases := []struct {
		name        string
		contentType string
		format      string
		body        string
	}{
		{
			name:        "json_schema",
			contentType: "application/schema+json",
			format:      "markdown",
			body:        "{\n  \"$schema\": \"https://json-schema.org/draft/2020-12/schema\",\n  \"description\": \"" + asciiPadding + " — 中文示例\",\n  \"properties\": {\n    \"type\": {\"const\": \"Result<T, E>\"}\n  }\n}\n",
		},
		{
			name:        "yaml",
			contentType: "application/yaml",
			format:      "markdown",
			body:        "openapi: 3.1.0\ninfo:\n  title: \"Spec — 接口文档\"\n  padding: \"" + asciiPadding + "\"\npaths:\n  /v1/items:\n    get:\n      summary: List<Item>\n",
		},
		{
			name:        "yaml_even_with_html_format_stays_verbatim",
			contentType: "application/x-yaml",
			format:      "html",
			body:        "generic: Map<string, Vec<u8>>\n  nested: true\n",
		},
		{
			name:        "atom_xml",
			contentType: "application/atom+xml",
			format:      "markdown",
			body:        "<?xml version=\"1.0\"?>\n<feed>\n  <title>Releases</title>\n</feed>\n",
		},
		{
			name:        "empty_body",
			contentType: "text/plain",
			format:      "markdown",
			body:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
			if err != nil {
				t.Fatalf("NewFetch() error = %v", err)
			}
			result, err := fetch.Call(context.Background(), tool.Call{
				Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":%q}`, server.URL, tc.format)),
			})
			if err != nil {
				t.Fatalf("Call() error = %v", err)
			}
			payload := resultPayload(t, result)
			if payload["status"] != "completed" {
				t.Fatalf("status = %#v, want completed", payload["status"])
			}
			if got, _ := payload["content"].(string); got != tc.body {
				t.Fatalf("content mismatch for %s:\ngot:  %q\nwant: %q", tc.contentType, got, tc.body)
			}
		})
	}
}

func TestFetchToolClassifiesBeforeDecodeAndRejectsBinariesAndPDF(t *testing.T) {
	t.Parallel()

	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R', 0x00, 0x01}
	pdfBytes := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n\x00\x01\x02%%EOF\n")
	rawBinary := []byte("HDR\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x00binarypayload")

	t.Run("known_binary_mime_rejected_early_without_reading_body", func(t *testing.T) {
		t.Parallel()
		var bodyRead atomic.Bool
		client := &http.Client{
			Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 50 * 1024 * 1024, // exceeds MaxResponseBytes, should still classify unsupported early
					Header:        http.Header{"Content-Type": {"image/png"}},
					Body: &trackingReader{
						data: pngBytes,
						onRead: func() {
							bodyRead.Store(true)
						},
					},
					Request: req,
				}, nil
			}),
		}
		fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
		if err != nil {
			t.Fatalf("NewFetch() error = %v", err)
		}
		res, err := fetch.Call(context.Background(), tool.Call{
			Input: json.RawMessage(`{"url":"http://web-fetch.test/logo.png"}`),
		})
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		payload := resultPayload(t, res)
		if payload["status"] != "unsupported" {
			t.Fatalf("status = %#v, want unsupported", payload["status"])
		}
		if _, hasContent := payload["content"]; hasContent {
			t.Fatalf("unsupported binary response must not contain content: %#v", payload)
		}
		if bodyRead.Load() {
			t.Fatal("known unsupported binary body was read; expected early rejection before download")
		}
	})

	t.Run("mislabeled_binary_as_text_plain_rejected", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			mime string
			data []byte
		}{
			{name: "png_as_text", mime: "text/plain; charset=utf-8", data: pngBytes},
			{name: "nul_binary_as_html", mime: "text/html; charset=utf-8", data: rawBinary},
			{name: "pdf_as_text", mime: "text/plain", data: pdfBytes},
			{name: "missing_mime_binary", mime: "", data: rawBinary},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.mime != "" {
						w.Header().Set("Content-Type", tc.mime)
					}
					_, _ = w.Write(tc.data)
				}))
				defer server.Close()

				fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
				if err != nil {
					t.Fatalf("NewFetch() error = %v", err)
				}
				res, err := fetch.Call(context.Background(), tool.Call{
					Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, server.URL)),
				})
				if err != nil {
					t.Fatalf("Call() error = %v", err)
				}
				payload := resultPayload(t, res)
				if payload["status"] != "unsupported" {
					t.Fatalf("status = %#v, want unsupported: %#v", payload["status"], payload)
				}
				if _, hasContent := payload["content"]; hasContent {
					t.Fatalf("mislabeled binary returned content: %#v", payload)
				}
			})
		}
	})

	t.Run("real_pdf_reports_clear_unsupported_message", func(t *testing.T) {
		t.Parallel()
		client := &http.Client{
			Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 20 * 1024 * 1024, // larger than 5 MiB download cap, still classified via bounded prefix
					Header:        http.Header{"Content-Type": {"application/pdf"}},
					Body:          io.NopCloser(bytes.NewReader(pdfBytes)),
					Request:       req,
				}, nil
			}),
		}
		fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
		if err != nil {
			t.Fatalf("NewFetch() error = %v", err)
		}
		res, err := fetch.Call(context.Background(), tool.Call{
			Input: json.RawMessage(`{"url":"http://web-fetch.test/spec.pdf"}`),
		})
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		payload := resultPayload(t, res)
		if payload["status"] != "unsupported" {
			t.Fatalf("status = %#v, want unsupported", payload["status"])
		}
		if payload["detected_type"] != "application/pdf" {
			t.Fatalf("detected_type = %#v, want application/pdf", payload["detected_type"])
		}
		if msg, _ := payload["message"].(string); !strings.Contains(msg, "PDF") || !strings.Contains(msg, "not extract") {
			t.Fatalf("message = %q, want clear PDF unsupported explanation", msg)
		}
		if _, hasContent := payload["content"]; hasContent {
			t.Fatalf("PDF unsupported response must not contain content")
		}
	})

	t.Run("html_served_at_pdf_url_renders_markdown", func(t *testing.T) {
		t.Parallel()
		for _, contentType := range []string{"text/html; charset=utf-8", "", "application/pdf"} {
			t.Run("ct_"+strings.ReplaceAll(contentType, "/", "_"), func(t *testing.T) {
				t.Parallel()
				client := &http.Client{
					Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						header := http.Header{}
						if contentType != "" {
							header.Set("Content-Type", contentType)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     header,
							Body:       io.NopCloser(strings.NewReader(`<!doctype html><html><body><main><h1>HTML Spec</h1><p>Served at a .pdf URL.</p></main></body></html>`)),
							Request:    req,
						}, nil
					}),
				}
				fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
				if err != nil {
					t.Fatalf("NewFetch() error = %v", err)
				}
				res, err := fetch.Call(context.Background(), tool.Call{
					Input: json.RawMessage(`{"url":"http://web-fetch.test/reference.pdf"}`),
				})
				if err != nil {
					t.Fatalf("Call() error = %v", err)
				}
				payload := resultPayload(t, res)
				if payload["status"] != "completed" {
					t.Fatalf("status = %#v, want completed for HTML at .pdf URL", payload["status"])
				}
				if content, _ := payload["content"].(string); !strings.Contains(content, "HTML Spec") || !strings.Contains(content, "Served at a .pdf URL.") {
					t.Fatalf("content = %q, want rendered HTML", content)
				}
			})
		}
	})

	t.Run("utf16_with_bom_is_decoded_not_rejected_as_binary", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		buf.Write([]byte{0xFF, 0xFE}) // UTF-16LE BOM
		for _, u := range utf16.Encode([]rune("API Key: test_123\n")) {
			_ = binary.Write(&buf, binary.LittleEndian, u)
		}
		server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(buf.Bytes())
		}))
		defer server.Close()

		fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
		if err != nil {
			t.Fatalf("NewFetch() error = %v", err)
		}
		res, err := fetch.Call(context.Background(), tool.Call{
			Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, server.URL)),
		})
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		payload := resultPayload(t, res)
		if payload["status"] != "completed" || payload["content"] != "API Key: test_123\n" {
			t.Fatalf("payload = %#v, want decoded UTF-16 text", payload)
		}
	})
}

func TestFetchToolRejectsOversizedChunkedResponseAndHonorsCancellation(t *testing.T) {
	t.Parallel()

	t.Run("chunked_oversized_stops_at_limit", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 16 * 1024
		var bytesRead atomic.Int64
		client := &http.Client{
			Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: -1, // chunked / unknown length
					Header:        http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
					Body: &infiniteTextReader{
						bytesRead: &bytesRead,
					},
					Request: req,
				}, nil
			}),
		}
		fetch, err := NewFetch(FetchConfig{
			Client:              client,
			AllowPrivateNetwork: true,
			MaxResponseBytes:    maxBytes,
		})
		if err != nil {
			t.Fatalf("NewFetch() error = %v", err)
		}
		_, err = fetch.Call(context.Background(), tool.Call{
			Input: json.RawMessage(`{"url":"http://web-fetch.test/stream"}`),
		})
		if err == nil || !strings.Contains(err.Error(), "response too large") {
			t.Fatalf("Call() error = %v, want response too large", err)
		}
		if got := bytesRead.Load(); got > maxBytes+1 {
			t.Fatalf("stream read %d bytes, want <= %d", got, maxBytes+1)
		}
	})

	t.Run("honors_context_cancellation_during_body_read", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		client := &http.Client{
			Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: -1,
					Header:        http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
					Body: &cancelOnReadBody{
						cancel: cancel,
					},
					Request: req,
				}, nil
			}),
		}
		fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
		if err != nil {
			t.Fatalf("NewFetch() error = %v", err)
		}
		_, err = fetch.Call(ctx, tool.Call{
			Input: json.RawMessage(`{"url":"http://web-fetch.test/slow"}`),
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Call() error = %v, want context.Canceled", err)
		}
	})
}

func TestDecodeBodyHTMLMetaCharsetAndPrecedence(t *testing.T) {
	t.Parallel()

	// 0xC3 0xA9 is simultaneously valid UTF-8 ("é") and valid Windows-1252 / ISO-8859-1 ("Ã©").
	dualValidBytes := []byte{0xC3, 0xA9}
	// Shift_JIS encoding of "日本語".
	shiftJISJapanese := []byte{0x93, 0xFA, 0x96, 0x7B, 0x8C, 0xEA}
	longASCIIPad := strings.Repeat("a", 1200)

	cases := []struct {
		name        string
		contentType string
		raw         []byte
		wantSubstr  string
		forbid      string
	}{
		{
			name:        "explicit_meta_windows_1252_with_utf8_valid_bytes",
			contentType: "text/html",
			raw:         append(append([]byte(`<!doctype html><html><head><meta charset="windows-1252"></head><body><main><p>Val: `), dualValidBytes...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "Val: Ã©",
			forbid:      "Val: é",
		},
		{
			name:        "explicit_meta_iso_8859_1_with_utf8_valid_bytes",
			contentType: "text/html",
			raw:         append(append([]byte(`<!doctype html><html><head><meta charset="iso-8859-1"></head><body><main><p>Val: `), dualValidBytes...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "Val: Ã©",
			forbid:      "Val: é",
		},
		{
			name:        "explicit_meta_http_equiv_iso_8859_1_with_utf8_valid_bytes",
			contentType: "text/html",
			raw:         append(append([]byte(`<!doctype html><html><head><meta http-equiv="Content-Type" content="text/html; charset=ISO-8859-1"></head><body><main><p>Val: `), dualValidBytes...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "Val: Ã©",
			forbid:      "Val: é",
		},
		{
			name:        "undeclared_html_long_ascii_prefix_preserves_utf8_after_1024",
			contentType: "text/html",
			raw:         []byte(`<!doctype html><html><body><main><p>` + longASCIIPad + `</p><p>UTF8: café — 中文🚀</p></main></body></html>`),
			wantSubstr:  "UTF8: café — 中文🚀",
		},
		{
			name:        "utf8_bom_overrides_http_and_meta_windows_1252",
			contentType: "text/html; charset=windows-1252",
			raw:         append(append([]byte{0xEF, 0xBB, 0xBF}, append([]byte(`<!doctype html><html><head><meta charset="windows-1252"></head><body><main><p>BOM: `), dualValidBytes...)...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "BOM: é",
			forbid:      "BOM: Ã©",
		},
		{
			name:        "http_utf8_overrides_meta_windows_1252",
			contentType: "text/html; charset=utf-8",
			raw:         append(append([]byte(`<!doctype html><html><head><meta charset="windows-1252"></head><body><main><p>HTTP: `), dualValidBytes...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "HTTP: é",
			forbid:      "HTTP: Ã©",
		},
		{
			name:        "http_windows_1252_overrides_meta_utf8",
			contentType: "text/html; charset=windows-1252",
			raw:         append(append([]byte(`<!doctype html><html><head><meta charset="utf-8"></head><body><main><p>HTTP1252: `), dualValidBytes...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "HTTP1252: Ã©",
			forbid:      "HTTP1252: é",
		},
		{
			name:        "meta_shift_jis_decodes_japanese",
			contentType: "text/html",
			raw:         append(append([]byte(`<!doctype html><html><head><meta charset="Shift_JIS"></head><body><main><p>SJIS: `), shiftJISJapanese...), []byte(`</p></main></body></html>`)...),
			wantSubstr:  "SJIS: 日本語",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write(tc.raw)
			}))
			defer server.Close()

			fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
			if err != nil {
				t.Fatalf("NewFetch() error = %v", err)
			}
			res, err := fetch.Call(context.Background(), tool.Call{
				Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, server.URL)),
			})
			if err != nil {
				t.Fatalf("Call() error = %v", err)
			}
			payload := resultPayload(t, res)
			content, _ := payload["content"].(string)
			if !strings.Contains(content, tc.wantSubstr) {
				t.Fatalf("content = %q, want substring %q", content, tc.wantSubstr)
			}
			if tc.forbid != "" && strings.Contains(content, tc.forbid) {
				t.Fatalf("content = %q, must not contain %q", content, tc.forbid)
			}
		})
	}
}

func TestHeadingTitlePreservesLiteralHashes(t *testing.T) {
	t.Parallel()

	atxCases := []struct {
		line      string
		wantLevel int
		wantTitle string
		wantOK    bool
	}{
		{line: "## C#", wantLevel: 2, wantTitle: "C#", wantOK: true},
		{line: "### F#", wantLevel: 3, wantTitle: "F#", wantOK: true},
		{line: "## C# ##", wantLevel: 2, wantTitle: "C#", wantOK: true},
		{line: "## F#\t###", wantLevel: 2, wantTitle: "F#", wantOK: true},
		{line: "## Topic ###", wantLevel: 2, wantTitle: "Topic", wantOK: true},
		{line: "## #pragma once", wantLevel: 2, wantTitle: "#pragma once", wantOK: true},
		{line: "## ###", wantOK: false},
	}
	for _, tc := range atxCases {
		level, title, ok := parseMarkdownATXHeading(tc.line)
		if ok != tc.wantOK || level != tc.wantLevel || title != tc.wantTitle {
			t.Fatalf("parseMarkdownATXHeading(%q) = (%d, %q, %v), want (%d, %q, %v)",
				tc.line, level, title, ok, tc.wantLevel, tc.wantTitle, tc.wantOK)
		}
	}

	if got := cleanHeadingTitle("C#"); got != "C#" {
		t.Fatalf("cleanHeadingTitle(\"C#\") = %q, want \"C#\"", got)
	}
	if got := cleanHeadingTitle("F# #"); got != "F#" {
		t.Fatalf("cleanHeadingTitle(\"F# #\") = %q, want \"F#\"", got)
	}
	if got := cleanHeadingTitle("#pragma"); got != "#pragma" {
		t.Fatalf("cleanHeadingTitle(\"#pragma\") = %q, want \"#pragma\"", got)
	}

	// End-to-end HTML headings with literal hashes (with and without decorative permalink "#")
	// across markdown, text, and html formats.
	htmlDoc := `<!doctype html><html><body><main>
<h1 id="lang-guide">Language Guide</h1>
<h2 id="csharp">C#</h2>
<p>CSHARP_TOKEN is documented under C#.</p>
<h2 id="fsharp">F# <a class="headerlink" href="#fsharp">#</a></h2>
<p>FSHARP_TOKEN is documented under F#.</p>
<h2 id="pragma">#pragma</h2>
<p>PRAGMA_TOKEN is documented under #pragma.</p>
</main></body></html>`

	server := newWebTestHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, htmlDoc)
	}))
	defer server.Close()

	fetch, err := NewFetch(FetchConfig{Client: server.Client(), AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	for _, format := range []string{"markdown", "text", "html"} {
		for _, tc := range []struct {
			token      string
			wantTitle  string
			wantAnchor string
		}{
			{token: "CSHARP_TOKEN", wantTitle: "C#", wantAnchor: "csharp"},
			{token: "FSHARP_TOKEN", wantTitle: "F#", wantAnchor: "fsharp"},
			{token: "PRAGMA_TOKEN", wantTitle: "#pragma", wantAnchor: "pragma"},
		} {
			res, err := fetch.Call(context.Background(), tool.Call{
				Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":%q,"find":%q}`, server.URL, format, tc.token)),
			})
			if err != nil {
				t.Fatalf("format=%s token=%s Call() error = %v", format, tc.token, err)
			}
			matches := resultPayload(t, res)["matches"].([]any)
			if len(matches) != 1 {
				t.Fatalf("format=%s token=%s matches=%d, want 1", format, tc.token, len(matches))
			}
			m := matches[0].(map[string]any)
			if m["section"] != tc.wantTitle || m["section_anchor"] != tc.wantAnchor {
				t.Fatalf("format=%s token=%s section=%#v anchor=%#v, want %q / %q",
					format, tc.token, m["section"], m["section_anchor"], tc.wantTitle, tc.wantAnchor)
			}
		}
	}
}

func TestResolveBaseURLRejectsUnsafeSchemesAndMissingHost(t *testing.T) {
	t.Parallel()

	finalURL := "http://web-fetch.test/api/v2/reference.html"
	cases := []struct {
		name     string
		baseHref string
		wantLink string
	}{
		{
			name:     "valid_relative_http_base",
			baseHref: "/docs/v3/",
			wantLink: "http://web-fetch.test/docs/v3/auth.html",
		},
		{
			name:     "valid_absolute_https_base",
			baseHref: "https://cdn.web-fetch.test/spec/",
			wantLink: "https://cdn.web-fetch.test/spec/auth.html",
		},
		{
			name:     "reject_javascript_base",
			baseHref: "javascript:alert(1)",
			wantLink: "http://web-fetch.test/api/v2/auth.html",
		},
		{
			name:     "reject_file_base",
			baseHref: "file:///etc/passwd",
			wantLink: "http://web-fetch.test/api/v2/auth.html",
		},
		{
			name:     "reject_data_base",
			baseHref: "data:text/html,ignored",
			wantLink: "http://web-fetch.test/api/v2/auth.html",
		},
		{
			name:     "reject_http_missing_hostname",
			baseHref: "http:///no-host/path/",
			wantLink: "http://web-fetch.test/api/v2/auth.html",
		},
		{
			name:     "reject_mailto_base",
			baseHref: "mailto:docs@example.com",
			wantLink: "http://web-fetch.test/api/v2/auth.html",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := fmt.Sprintf(`<!doctype html><html><head><base href=%q></head><body><main><h1>Docs</h1><p>Read <a href="auth.html">Auth</a>.</p></main></body></html>`, tc.baseHref)
			client := &http.Client{
				Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    req,
					}, nil
				}),
			}
			fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
			if err != nil {
				t.Fatalf("NewFetch() error = %v", err)
			}
			res, err := fetch.Call(context.Background(), tool.Call{
				Input: json.RawMessage(fmt.Sprintf(`{"url":%q}`, finalURL)),
			})
			if err != nil {
				t.Fatalf("Call() error = %v", err)
			}
			content, _ := resultPayload(t, res)["content"].(string)
			wantMD := fmt.Sprintf("[Auth](%s)", tc.wantLink)
			if !strings.Contains(content, wantMD) {
				t.Fatalf("base=%q rendered content = %q, want %q", tc.baseHref, content, wantMD)
			}
		})
	}
}

func TestExtractHTMLTextSectionsIgnoresTOCAndProseDuplicates(t *testing.T) {
	t.Parallel()

	// Include TOC links, prose references, comments, and multibyte UTF-8 text before the real <h2> tags.
	htmlDoc := `<!doctype html><html><body>
<nav>
  <ul>
    <li><a href="#overview">Overview</a></li>
    <li><a href="#parameters">Parameters</a></li>
  </ul>
</nav>
<main>
  <p>PRE_HEADING_TOKEN mentions Overview and Parameters in prose（中文说明🚀）before real headings.</p>
  <!-- <h2>Parameters</h2> -->
  <h2>Overview</h2>
  <p>OVERVIEW_BODY_TOKEN belongs to Overview.</p>
  <h2 id="parameters">Parameters <a href="#parameters">#</a></h2>
  <p>PARAMS_BODY_TOKEN belongs to Parameters.</p>
</main>
</body></html>`

	client := &http.Client{
		Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(htmlDoc)),
				Request:    req,
			}, nil
		}),
	}
	fetch, err := NewFetch(FetchConfig{Client: client, AllowPrivateNetwork: true})
	if err != nil {
		t.Fatalf("NewFetch() error = %v", err)
	}

	pageURL := "http://web-fetch.test/docs/ref.html"

	// Render full sanitized HTML and verify extracted section offsets point at real <h2> tags.
	rendered := renderHTMLDocument(htmlDoc, pageURL, "html", true)
	if len(rendered.Sections) != 2 {
		t.Fatalf("sections = %#v, want 2 real headings", rendered.Sections)
	}
	for i, wantTag := range []string{"<h2>Overview</h2>", `<h2 id="parameters">`} {
		gotByte := runeOffsetToByteIndex(rendered.Content, rendered.Sections[i].Offset)
		if !strings.HasPrefix(rendered.Content[gotByte:], wantTag) {
			t.Fatalf("section[%d] offset=%d points to %q, want prefix %q",
				i, rendered.Sections[i].Offset, rendered.Content[gotByte:min(len(rendered.Content), gotByte+40)], wantTag)
		}
	}

	// Verify find on format=html with full_page=true attributes matches strictly to actual headings.
	for _, tc := range []struct {
		needle     string
		wantSec    any
		wantAnchor any
	}{
		{needle: "PRE_HEADING_TOKEN", wantSec: nil, wantAnchor: nil},
		{needle: "OVERVIEW_BODY_TOKEN", wantSec: "Overview", wantAnchor: nil},
		{needle: "PARAMS_BODY_TOKEN", wantSec: "Parameters", wantAnchor: "parameters"},
	} {
		res, err := fetch.Call(context.Background(), tool.Call{
			Input: json.RawMessage(fmt.Sprintf(`{"url":%q,"format":"html","full_page":true,"find":%q}`, pageURL, tc.needle)),
		})
		if err != nil {
			t.Fatalf("find %s error = %v", tc.needle, err)
		}
		matches := resultPayload(t, res)["matches"].([]any)
		if len(matches) != 1 {
			t.Fatalf("find %s matches = %d, want 1", tc.needle, len(matches))
		}
		m := matches[0].(map[string]any)
		if m["section"] != tc.wantSec || m["section_anchor"] != tc.wantAnchor {
			t.Fatalf("find %s got section=%#v anchor=%#v, want %#v / %#v",
				tc.needle, m["section"], m["section_anchor"], tc.wantSec, tc.wantAnchor)
		}
	}
}

func TestMatchExcerptAndJSONBudgetStrictBounds(t *testing.T) {
	t.Parallel()

	t.Run("buildMatchExcerpt_strict_maxExcerptRunes_with_ellipses_and_multibyte", func(t *testing.T) {
		t.Parallel()
		content := "前导第一行\n前导第二行🚀" + strings.Repeat("甲乙丙丁", 20) + "TARGET_🚀_目标" + strings.Repeat("戊己庚辛", 20) + "\n尾随行"
		needle := "TARGET_🚀_目标"
		matchStart := strings.Index(content, needle)
		matchEnd := matchStart + len(needle)
		matchRune := utf8.RuneCountInString(content[:matchStart])

		// Test tight and medium budgets including boundary values where dual ellipses matter.
		for _, limit := range []int{1, 2, 3, 4, 5, 10, 11, 12, 13, 14, 20, 40, 120} {
			excerpt, _ := buildMatchExcerpt(content, matchStart, matchEnd, matchRune, limit)
			if !utf8.ValidString(excerpt) {
				t.Fatalf("limit=%d produced invalid UTF-8: %q", limit, excerpt)
			}
			gotRunes := utf8.RuneCountInString(excerpt)
			if gotRunes > limit {
				t.Fatalf("limit=%d excerpt rune count = %d (> %d): %q", limit, gotRunes, limit, excerpt)
			}
			if limit >= utf8.RuneCountInString(needle)+2 && !strings.Contains(excerpt, needle) {
				t.Fatalf("limit=%d excerpt lost needle %q: %q", limit, needle, excerpt)
			}
		}

		// Also verify match at start and end of content (single ellipsis cases).
		edgeContent := "MATCH_中" + strings.Repeat("文字", 30)
		for _, limit := range []int{1, 2, 3, 7, 8, 9, 15} {
			ex, _ := buildMatchExcerpt(edgeContent, 0, len("MATCH_中"), 0, limit)
			if got := utf8.RuneCountInString(ex); got > limit || !utf8.ValidString(ex) {
				t.Fatalf("start-edge limit=%d invalid or exceeded: runes=%d ex=%q", limit, got, ex)
			}
		}
		tailNeedle := "END_🚀"
		tailContent := strings.Repeat("文字", 30) + tailNeedle
		tailStart := len(tailContent) - len(tailNeedle)
		tailRune := utf8.RuneCountInString(tailContent[:tailStart])
		for _, limit := range []int{1, 2, 3, 5, 6, 7, 15} {
			ex, _ := buildMatchExcerpt(tailContent, tailStart, len(tailContent), tailRune, limit)
			if got := utf8.RuneCountInString(ex); got > limit || !utf8.ValidString(ex) {
				t.Fatalf("end-edge limit=%d invalid or exceeded: runes=%d ex=%q", limit, got, ex)
			}
		}
	})

	t.Run("trimExcerptToJSONBudget_strict_json_byte_ceiling_and_multibyte_escapes", func(t *testing.T) {
		t.Parallel()
		needle := `Result<中文🚀, "&">`
		excerpt := "…前缀<tag>&\"引号\"🚀" + needle + "后缀<tag>&\"引号\"中文🚀…"

		for _, budget := range []int{2, 5, 8, 10, 12, 16, 20, 32, 48, 64, 96, 128} {
			trimmed := trimExcerptToJSONBudget(excerpt, needle, budget)
			if !utf8.ValidString(trimmed) {
				t.Fatalf("budget=%d invalid UTF-8: %q", budget, trimmed)
			}
			encoded, err := json.Marshal(trimmed)
			if err != nil {
				t.Fatalf("budget=%d json.Marshal error = %v", budget, err)
			}
			if len(encoded) > budget {
				t.Fatalf("budget=%d actual JSON encoded length = %d (> %d): %s", budget, len(encoded), budget, string(encoded))
			}
			if got := jsonEncodedStringBytes(trimmed); got != len(encoded) {
				t.Fatalf("budget=%d jsonEncodedStringBytes=%d != len(json.Marshal)=%d for %q", budget, got, len(encoded), trimmed)
			}
		}

		// Fallback path when needle is absent also strictly respects budget.
		for _, budget := range []int{5, 8, 12, 20, 40} {
			trimmed := trimExcerptToJSONBudget(excerpt, "NOT_PRESENT", budget)
			encoded, err := json.Marshal(trimmed)
			if err != nil {
				t.Fatalf("fallback budget=%d json.Marshal error = %v", budget, err)
			}
			if len(encoded) > budget || !utf8.ValidString(trimmed) {
				t.Fatalf("fallback budget=%d len=%d (> %d): %s", budget, len(encoded), budget, string(encoded))
			}
		}
	})
}

type trackingReader struct {
	data   []byte
	pos    int
	onRead func()
}

func (r *trackingReader) Read(p []byte) (int, error) {
	if r.onRead != nil {
		r.onRead()
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (*trackingReader) Close() error { return nil }

type infiniteTextReader struct {
	bytesRead *atomic.Int64
}

func (r *infiniteTextReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	r.bytesRead.Add(int64(len(p)))
	return len(p), nil
}

func (*infiniteTextReader) Close() error { return nil }

type cancelOnReadBody struct {
	cancel context.CancelFunc
	calls  int
}

func (b *cancelOnReadBody) Read(p []byte) (int, error) {
	b.calls++
	if b.calls == 1 {
		n := copy(p, "initial text chunk\n")
		b.cancel()
		return n, nil
	}
	return 0, context.Canceled
}

func (*cancelOnReadBody) Close() error { return nil }

type webTestHTTPServer struct {
	URL     string
	handler http.Handler
}

func newWebTestHTTPServer(handler http.Handler) *webTestHTTPServer {
	return &webTestHTTPServer{
		URL:     "http://web-fetch.test",
		handler: handler,
	}
}

func (s *webTestHTTPServer) Client() *http.Client {
	return &http.Client{Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		s.handler.ServeHTTP(recorder, req)
		response := recorder.Result()
		response.Request = req
		return response, nil
	})}
}

func (*webTestHTTPServer) Close() {}

type webRoundTripFunc func(*http.Request) (*http.Response, error)

func (f webRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
