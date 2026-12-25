package modelcatalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string, etag string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	if etag != "" {
		h.Set("ETag", etag)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const sampleModelsDevV1 = `{
  "openai": {
    "models": {
      "gpt-6.3-astra": {
        "id": "gpt-6.3-astra",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "pdf", "audio"], "output": ["text"]},
        "limit": {"context": 1050000, "input": 922000, "output": 128000}
      },
      "gpt-5.4-mini": {
        "id": "gpt-5.4-mini",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["none", "low", "medium", "high", "xhigh"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image"], "output": ["text"]},
        "limit": {"context": 400000, "input": 272000, "output": 128000}
      }
    }
  },
  "anthropic": {
    "models": {
      "claude-sonnet-5-6": {
        "id": "claude-sonnet-5-6",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "pdf"], "output": ["text"]},
        "limit": {"context": 1000000, "output": 128000}
      }
    }
  },
  "untrusted-aggregator": {
    "models": {
      "gpt-6.3-astra": {
        "id": "gpt-6.3-astra",
        "limit": {"context": 16000, "output": 1000}
      }
    }
  }
}`

const sampleModelsDevV2 = `{
  "openai": {
    "models": {
      "gpt-6.3-astra": {
        "id": "gpt-6.3-astra",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "xhigh", "max"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image", "pdf", "audio"], "output": ["text"]},
        "limit": {"context": 1050000, "input": 922000, "output": 128000}
      },
      "gpt-6.4-nova": {
        "id": "gpt-6.4-nova",
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
        "tool_call": true,
        "structured_output": true,
        "modalities": {"input": ["text", "image"], "output": ["text"]},
        "limit": {"context": 2000000, "input": 1800000, "output": 200000}
      }
    }
  }
}`

func TestStoreOnDemandFetchAtomicCacheReloadAndNoUserUpload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cachePath := DefaultCachePath(dir)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	var fetches atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		fetches.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != DefaultModelsDevURL {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
		if r.URL.RawQuery != "" {
			t.Errorf("query parameters leaked: %q", r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("credentials leaked in headers: %v", r.Header)
		}
		if got := r.Header.Get("User-Agent"); got != "caelis" {
			t.Errorf("User-Agent = %q, want caelis", got)
		}
		return jsonResponse(http.StatusOK, sampleModelsDevV1, `"etag-v1"`), nil
	})}

	store := NewStore(StoreOptions{
		CachePath:  cachePath,
		HTTPClient: client,
		Clock:      func() time.Time { return now },
	})
	defer store.Close()

	// NewStore and Lookup (inference hot path) must never hit the network.
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); ok {
		t.Fatal("unexpected hit before on-demand sync")
	}
	if fetches.Load() != 0 {
		t.Fatalf("fetches before Ensure = %d, want 0", fetches.Load())
	}

	// First on-demand Ensure fetches and writes persistent cache atomically.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	if fetches.Load() != 1 {
		t.Fatalf("fetches after initial Ensure = %d, want 1", fetches.Load())
	}
	caps, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"})
	if !ok || caps.ContextWindowTokens != 400000 || caps.MaxInputTokens != 272000 || caps.MaxOutputTokens != 128000 || !caps.SupportsImages {
		t.Fatalf("gpt-5.4-mini after fetch = %+v, ok=%t", caps, ok)
	}
	// Fresh cache serves subsequent Ensure without network.
	store.Ensure(t.Context(), CanonicalKey{Provider: "anthropic", Model: "claude-sonnet-5-6"})
	if fetches.Load() != 1 {
		t.Fatalf("fetches on fresh cache hit = %d, want 1", fetches.Load())
	}

	// Verify file permissions and no leftover temp files.
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("cache file missing: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache file mode = %o, want owner-only", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(cachePath) {
		t.Fatalf("unexpected files in cache dir: %+v", entries)
	}

	// Fresh offline Store reloads the persisted disk cache without network I/O.
	reloaded := NewStore(StoreOptions{
		CachePath:     cachePath,
		DisableRemote: true,
		Clock:         func() time.Time { return now },
	})
	defer reloaded.Close()
	claude, ok := reloaded.Lookup("anthropic/claude-sonnet-5-6", LookupOptions{Channel: "magpie", API: "openai_responses"})
	if !ok || claude.ContextWindowTokens != 1000000 || claude.MaxOutputTokens != 128000 || !slices.Equal(claude.ReasoningEfforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("reloaded claude = %+v, ok=%t", claude, ok)
	}
}

func TestStoreStaleWhileRevalidateWithETag304And200(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cachePath := DefaultCachePath(dir)

	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	releaseBG := make(chan struct{})
	bgStarted := make(chan struct{}, 2)
	var step atomic.Int32
	var seenIfNoneMatch []string

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := step.Add(1)
		mu.Lock()
		seenIfNoneMatch = append(seenIfNoneMatch, r.Header.Get("If-None-Match"))
		mu.Unlock()
		switch n {
		case 1:
			return jsonResponse(http.StatusOK, sampleModelsDevV1, `"etag-v1"`), nil
		case 2:
			bgStarted <- struct{}{}
			<-releaseBG
			return jsonResponse(http.StatusNotModified, "", `"etag-v1"`), nil
		case 3:
			return jsonResponse(http.StatusOK, sampleModelsDevV2, `"etag-v2"`), nil
		default:
			t.Errorf("unexpected extra fetch #%d", n)
			return jsonResponse(http.StatusInternalServerError, "", ""), nil
		}
	})}

	store := NewStore(StoreOptions{
		CachePath:  cachePath,
		HTTPClient: client,
		TTL:        24 * time.Hour,
		Clock:      getNow,
	})
	defer store.Close()

	// 1. Initial sync populates v1.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("initial sync did not populate gpt-5.4-mini")
	}

	// 2. Advance past 24h TTL: Ensure must return stale data immediately while
	//    one background conditional refresh runs with If-None-Match.
	advance(25 * time.Hour)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	// Second concurrent stale Ensure must deduplicate and not start another fetch.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	// Stale value is still immediately readable before background completes.
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("stale cache value unavailable while background refresh in flight")
	}
	<-bgStarted
	close(releaseBG)

	// Wait for background refresh goroutine to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		store.mu.Lock()
		idle := store.inFlight == nil
		fetched := store.fetchedAt
		store.mu.Unlock()
		if idle && fetched.Equal(getNow()) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if step.Load() != 2 {
		t.Fatalf("fetch count after 304 SWR = %d, want 2", step.Load())
	}
	// Still readable after 304 Not Modified.
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("cache lost after 304 Not Modified")
	}

	// 3. Advance past TTL again and perform manual Refresh returning 200 with v2.
	advance(25 * time.Hour)
	res, err := store.Refresh(t.Context())
	if err != nil || res.Status != RefreshUpdated || res.ETag != `"etag-v2"` {
		t.Fatalf("Refresh() = %+v, %v", res, err)
	}
	nova, ok := store.Lookup("gpt-6.4-nova", LookupOptions{Channel: "custom", API: "openai_responses"})
	if !ok || nova.ContextWindowTokens != 2000000 || nova.MaxInputTokens != 1800000 || nova.MaxOutputTokens != 200000 {
		t.Fatalf("updated gpt-6.4-nova = %+v, ok=%t", nova, ok)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seenIfNoneMatch, []string{"", `"etag-v1"`, `"etag-v1"`}) {
		t.Fatalf("If-None-Match sequence = %v", seenIfNoneMatch)
	}
}

func TestStoreMissingKeyRateLimitedRefreshAndManualBypass(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return jsonResponse(http.StatusOK, sampleModelsDevV1, `"v1"`), nil
		case 2:
			return jsonResponse(http.StatusNotModified, "", `"v1"`), nil
		default:
			return jsonResponse(http.StatusOK, sampleModelsDevV2, `"v2"`), nil
		}
	})}

	store := NewStore(StoreOptions{
		HTTPClient:          client,
		TTL:                 24 * time.Hour,
		MissRefreshInterval: 15 * time.Minute,
		Clock:               getNow,
	})
	defer store.Close()

	// Initial fetch loads v1.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Missing canonical model triggers one rate-limited refresh.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
	if calls.Load() != 2 {
		t.Fatalf("calls after first miss = %d, want 2", calls.Load())
	}

	// Second miss within 15m cooldown must NOT trigger another HTTP call.
	advance(5 * time.Minute)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.9-unlisted"})
	if calls.Load() != 2 {
		t.Fatalf("calls during miss cooldown = %d, want 2", calls.Load())
	}

	// After cooldown elapses, miss refresh fires and pulls v2.
	advance(11 * time.Minute)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
	if calls.Load() != 3 {
		t.Fatalf("calls after cooldown = %d, want 3", calls.Load())
	}
	if _, ok := store.Lookup("gpt-6.4-nova", LookupOptions{Channel: "chatgpt", API: "chatgpt"}); !ok {
		t.Fatal("gpt-6.4-nova missing after miss refresh")
	}

	// Manual Refresh bypasses TTL and cooldown.
	res, err := store.Refresh(t.Context())
	if err != nil || res.Status != RefreshUpdated || calls.Load() != 4 {
		t.Fatalf("manual Refresh = %+v, %v (calls=%d)", res, err, calls.Load())
	}
}

func TestStoreConcurrentDeduplicationAndFailureBackoffFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cachePath := DefaultCachePath(dir)
	// Seed a corrupt cache file to verify graceful fallback.
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	gate := make(chan struct{})
	failMode := atomic.Bool{}
	failMode.Store(true)

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			<-gate
		}
		if failMode.Load() {
			if n == 1 {
				return jsonResponse(http.StatusInternalServerError, "upstream down", ""), nil
			}
			return nil, errors.New("network unreachable")
		}
		return jsonResponse(http.StatusOK, sampleModelsDevV1, `"recovered"`), nil
	})}

	store := NewStore(StoreOptions{
		CachePath:  cachePath,
		HTTPClient: client,
		MinBackoff: 1 * time.Minute,
		MaxBackoff: 4 * time.Minute,
		Clock:      getNow,
	})
	defer store.Close()

	// 16 concurrent callers share one singleflight fetch.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("concurrent callers made %d fetches, want 1", calls.Load())
	}
	// Built-in lightweight fallback remains available despite corrupt disk + HTTP 500.
	astra, ok := store.Lookup("gpt-6.3-astra", LookupOptions{Channel: "chatgpt", API: "chatgpt", AllowChannelSpecials: true})
	if !ok || astra.ContextWindowTokens != 1050000 || astra.MaxInputTokens != 922000 || astra.MaxOutputTokens != 128000 {
		t.Fatalf("builtin fallback after failure = %+v, ok=%t", astra, ok)
	}

	// Within 1m backoff, Ensure does not hit upstream.
	advance(30 * time.Second)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	if calls.Load() != 1 {
		t.Fatalf("calls during 1m backoff = %d, want 1", calls.Load())
	}

	// After 1m backoff expires, second failure doubles backoff to 2m.
	advance(31 * time.Second)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	if calls.Load() != 2 {
		t.Fatalf("calls after first backoff = %d, want 2", calls.Load())
	}
	advance(90 * time.Second)
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
	if calls.Load() != 2 {
		t.Fatalf("calls during doubled 2m backoff = %d, want 2", calls.Load())
	}

	// Manual Refresh bypasses backoff and recovers cache.
	failMode.Store(false)
	res, err := store.Refresh(t.Context())
	if err != nil || res.Status != RefreshUpdated || calls.Load() != 3 {
		t.Fatalf("manual Refresh recovery = %+v, %v (calls=%d)", res, err, calls.Load())
	}
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("gpt-5.4-mini unavailable after recovery")
	}

	// Subsequent failure during manual Refresh preserves existing cached snapshot.
	failMode.Store(true)
	if _, err := store.Refresh(t.Context()); err == nil {
		t.Fatal("expected error from failing manual Refresh")
	}
	if _, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("failed refresh discarded previously cached snapshot")
	}
}

func TestStoreCloseCancelsBlockedRefreshCleanly(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	store := NewStore(StoreOptions{
		HTTPClient:          client,
		InitialFetchTimeout: 20 * time.Millisecond,
		RefreshTimeout:      10 * time.Second,
	})
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
	<-started
	done := make(chan struct{})
	go func() {
		_ = store.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Store.Close blocked on cancelled refresh")
	}
}

// TestModelsDevRealPublicPayloadCompatibility verifies parsing against a local
// copy of https://models.dev/api.json when CAELIS_MODELS_DEV_SAMPLE_FILE is
// explicitly provided; ordinary offline test runs skip it without network I/O.
func TestModelsDevRealPublicPayloadCompatibility(t *testing.T) {
	path := strings.TrimSpace(os.Getenv("CAELIS_MODELS_DEV_SAMPLE_FILE"))
	if path == "" {
		t.Skip("set CAELIS_MODELS_DEV_SAMPLE_FILE to verify a downloaded models.dev api.json payload")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	models, err := ParseModelsDevPayload(raw)
	if err != nil {
		t.Fatalf("ParseModelsDevPayload() error = %v", err)
	}
	astra, ok := models["openai/gpt-6.3-astra"]
	if !ok {
		t.Fatal("openai/gpt-6.3-astra missing from parsed models.dev payload")
	}
	if astra.ContextWindowTokens != 1050000 || astra.MaxInputTokens != 922000 || astra.MaxOutputTokens != 128000 || !astra.SupportsImages || !astra.SupportsAudio {
		t.Fatalf("real openai/gpt-6.3-astra = %+v", astra)
	}
	grok, ok := models["xai/grok-4.7"]
	if !ok || grok.ContextWindowTokens != 500000 || grok.MaxOutputTokens != 500000 || !grok.SupportsImages {
		t.Fatalf("real xai/grok-4.7 = %+v, ok=%t", grok, ok)
	}
	ds, ok := models["deepseek/deepseek-flash"]
	if !ok || ds.ContextWindowTokens != 1048576 || ds.MaxOutputTokens != 393216 || ds.ReasoningMode != ReasoningModeToggle {
		t.Fatalf("real deepseek/deepseek-flash = %+v, ok=%t", ds, ok)
	}
	mimo, ok := models["xiaomi/mimo-v2.6-pro"]
	if !ok || mimo.ContextWindowTokens != 1048576 || mimo.MaxOutputTokens != 131072 || mimo.ReasoningMode != ReasoningModeToggle {
		t.Fatalf("real xiaomi/mimo-v2.6-pro = %+v, ok=%t", mimo, ok)
	}
}

func TestStoreEnsureBatchSingleBoundedWaitAndMissingKeyCheck(t *testing.T) {
	t.Parallel()

	t.Run("hung fetch waits once for whole batch", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		store := NewStore(StoreOptions{
			HTTPClient:          client,
			InitialFetchTimeout: 40 * time.Millisecond,
			RefreshTimeout:      5 * time.Second,
		})
		defer store.Close()

		start := time.Now()
		store.Ensure(t.Context(),
			CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"},
			CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"},
			CanonicalKey{Provider: "anthropic", Model: "claude-sonnet-5-6"},
		)
		elapsed := time.Since(start)
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if elapsed >= 110*time.Millisecond {
			t.Fatalf("batched Ensure waited %v, want single bounded wait (~40ms, not 3x40ms)", elapsed)
		}
	})

	t.Run("batch detects missing key alongside cached key", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return jsonResponse(http.StatusOK, sampleModelsDevV1, `"v1"`), nil
			}
			return jsonResponse(http.StatusOK, sampleModelsDevV2, `"v2"`), nil
		})}
		store := NewStore(StoreOptions{
			HTTPClient:          client,
			TTL:                 24 * time.Hour,
			MissRefreshInterval: 15 * time.Minute,
		})
		defer store.Close()

		store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
		if calls.Load() != 1 {
			t.Fatalf("initial calls = %d, want 1", calls.Load())
		}
		store.Ensure(t.Context(),
			CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"},
			CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"},
		)
		if calls.Load() != 2 {
			t.Fatalf("calls after batch with missing key = %d, want 2", calls.Load())
		}
		if _, ok := store.Lookup("gpt-6.4-nova", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
			t.Fatal("gpt-6.4-nova missing after batched miss refresh")
		}
	})
}

func TestStoreEnsurePreCanceledDoesNotFetchOrConsumeMissCooldown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return jsonResponse(http.StatusOK, sampleModelsDevV1, `"v1"`), nil
		}
		return jsonResponse(http.StatusOK, sampleModelsDevV2, `"v2"`), nil
	})}
	store := NewStore(StoreOptions{
		HTTPClient:          client,
		TTL:                 24 * time.Hour,
		MissRefreshInterval: 15 * time.Minute,
		Clock:               func() time.Time { return now },
	})
	defer store.Close()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	// Pre-canceled initial Ensure must not start any fetch.
	store.Ensure(canceledCtx, CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
	if calls.Load() != 0 {
		t.Fatalf("calls after pre-canceled initial Ensure = %d, want 0", calls.Load())
	}

	// Populate fresh cache v1.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
	if calls.Load() != 1 {
		t.Fatalf("calls after initial Ensure = %d, want 1", calls.Load())
	}

	// Pre-canceled miss Ensure must neither fetch nor consume miss cooldown.
	store.Ensure(canceledCtx, CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
	if calls.Load() != 1 {
		t.Fatalf("calls after pre-canceled miss Ensure = %d, want 1", calls.Load())
	}

	// Immediate non-canceled miss Ensure at the same timestamp must trigger a new fetch.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
	if calls.Load() != 2 {
		t.Fatalf("calls after live miss Ensure = %d, want 2 (cooldown was wrongly consumed)", calls.Load())
	}
	if _, ok := store.Lookup("gpt-6.4-nova", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("gpt-6.4-nova missing after live miss Ensure")
	}
}

func TestStoreEnsureMissingKeyJoinInFlightDoesNotConsumeMissCooldown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	var calls atomic.Int32
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return jsonResponse(http.StatusOK, sampleModelsDevV1, `"v1"`), nil
		case 2:
			close(secondStarted)
			<-releaseSecond
			return jsonResponse(http.StatusNotModified, "", `"v1"`), nil
		case 3:
			return jsonResponse(http.StatusOK, sampleModelsDevV2, `"v2"`), nil
		default:
			t.Errorf("unexpected extra fetch #%d", calls.Load())
			return jsonResponse(http.StatusNotModified, "", `"v2"`), nil
		}
	})}
	store := NewStore(StoreOptions{
		HTTPClient:          client,
		TTL:                 24 * time.Hour,
		MissRefreshInterval: 15 * time.Minute,
		InitialFetchTimeout: 2 * time.Second,
		Clock:               func() time.Time { return now },
	})
	defer store.Close()

	// 1. Seed fresh v1 cache.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.3-astra"})
	if calls.Load() != 1 {
		t.Fatalf("initial calls = %d, want 1", calls.Load())
	}

	// 2. Start an explicit Refresh that remains in flight.
	refreshDone := make(chan error, 1)
	go func() {
		_, err := store.Refresh(t.Context())
		refreshDone <- err
	}()
	<-secondStarted

	// 3. Missing-key Ensure joins the existing in-flight request without
	//    consuming miss-refresh cooldown.
	joinDone := make(chan struct{})
	go func() {
		store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
		close(joinDone)
	}()

	// Wait briefly until Ensure has joined, then release the in-flight request.
	time.Sleep(15 * time.Millisecond)
	close(releaseSecond)
	if err := <-refreshDone; err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	<-joinDone
	if calls.Load() != 2 {
		t.Fatalf("calls after joining in-flight refresh = %d, want 2", calls.Load())
	}

	// 4. Because step 3 joined an existing fetch instead of starting a new one,
	//    lastMissRefreshAt must still be unset and a miss Ensure at the exact
	//    same timestamp must immediately start fetch #3.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.4-nova"})
	if calls.Load() != 3 {
		t.Fatalf("calls after fresh miss Ensure = %d, want 3 (join wrongly consumed cooldown)", calls.Load())
	}
	if _, ok := store.Lookup("gpt-6.4-nova", LookupOptions{Channel: "custom", API: "openai_responses"}); !ok {
		t.Fatal("gpt-6.4-nova missing after miss fetch #3")
	}

	// 5. Now that fetch #3 actually started a miss refresh, cooldown applies.
	store.Ensure(t.Context(), CanonicalKey{Provider: "openai", Model: "gpt-6.9-unlisted"})
	if calls.Load() != 3 {
		t.Fatalf("calls during real miss cooldown = %d, want 3", calls.Load())
	}
}

func TestStoreEnsureCallerCancelKeepsSharedRefreshAlive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cachePath := DefaultCachePath(dir)

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		close(fetchStarted)
		select {
		case <-releaseFetch:
			return jsonResponse(http.StatusOK, sampleModelsDevV1, `"v1"`), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}
	store := NewStore(StoreOptions{
		CachePath:           cachePath,
		HTTPClient:          client,
		InitialFetchTimeout: 2 * time.Second,
		RefreshTimeout:      5 * time.Second,
	})
	defer store.Close()

	callerCtx, cancelCaller := context.WithCancel(t.Context())
	ensureDone := make(chan struct{})
	go func() {
		store.Ensure(callerCtx, CanonicalKey{Provider: "openai", Model: "gpt-5.4-mini"})
		close(ensureDone)
	}()

	<-fetchStarted
	cancelCaller()
	select {
	case <-ensureDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Ensure did not return promptly after caller context cancellation")
	}

	// Underlying shared refresh runs on store lifecycle and still completes.
	close(releaseFetch)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if caps, ok := store.Lookup("gpt-5.4-mini", LookupOptions{Channel: "custom", API: "openai_responses"}); ok && caps.ContextWindowTokens == 400000 {
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("shared refresh did not survive caller cancellation")
}

func TestParseModelsDevReasoningWithoutOptionsPreservesModeNone(t *testing.T) {
	t.Parallel()
	const payload = `{
	  "openai": {
	    "models": {
	      "o3-unlabeled": {
	        "id": "o3-unlabeled",
	        "reasoning": true,
	        "tool_call": true,
	        "modalities": {"input": ["text", "image"], "output": ["text"]},
	        "limit": {"context": 200000, "output": 100000}
	      }
	    }
	  }
	}`
	models, err := ParseModelsDevPayload([]byte(payload))
	if err != nil {
		t.Fatalf("ParseModelsDevPayload() error = %v", err)
	}
	caps, ok := models["openai/o3-unlabeled"]
	if !ok {
		t.Fatal("openai/o3-unlabeled missing from parsed models")
	}
	if !caps.SupportsReasoning {
		t.Fatalf("SupportsReasoning = false, want true")
	}
	if caps.ReasoningMode != ReasoningModeNone {
		t.Fatalf("ReasoningMode = %q, want %q (must not fabricate fixed mode)", caps.ReasoningMode, ReasoningModeNone)
	}
	if len(caps.ReasoningEfforts) != 0 || caps.DefaultReasoningEffort != "" {
		t.Fatalf("fabricated reasoning options: efforts=%v default=%q", caps.ReasoningEfforts, caps.DefaultReasoningEffort)
	}
	if levels := ReasoningLevelsFromCapabilities(caps); len(levels) != 0 {
		t.Fatalf("ReasoningLevelsFromCapabilities() = %v, want empty", levels)
	}
}
