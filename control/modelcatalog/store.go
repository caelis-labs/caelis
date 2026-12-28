package modelcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/platform/atomicfile"
)

const (
	// DefaultModelsDevURL is the public models.dev catalog endpoint.
	DefaultModelsDevURL = "https://models.dev/api.json"
	// Deprecated: Control retains these constants until the next breaking
	// release for source compatibility. Cache hits never expire or wait.
	DefaultCacheTTL = 24 * time.Hour
	// Deprecated: Ensure never waits for a fetch.
	DefaultInitialFetchTimeout = 5 * time.Second
	// DefaultMissRefreshInterval rate-limits on-demand refreshes triggered by a
	// missing canonical model entry across selections.
	DefaultMissRefreshInterval = 15 * time.Minute
	// DefaultRefreshTimeout bounds the underlying HTTP GET to models.dev.
	DefaultRefreshTimeout = 15 * time.Second
	// DefaultMinBackoff is the initial failure backoff duration.
	DefaultMinBackoff = 1 * time.Minute
	// DefaultMaxBackoff caps exponential failure backoff.
	DefaultMaxBackoff = 1 * time.Hour

	modelsDevCacheSchemaVersion = 1
	maxModelsDevBodyBytes       = 32 << 20 // 32 MiB hard read cap
	modelsDevUserAgent          = "caelis"
)

// DefaultCachePath returns the Control-owned persistent cache location beneath
// storeDir. An empty storeDir disables disk persistence.
func DefaultCachePath(storeDir string) string {
	storeDir = strings.TrimSpace(storeDir)
	if storeDir == "" {
		return ""
	}
	return filepath.Join(storeDir, "control", "models-dev-cache.json")
}

// StoreOptions configures one runtime model catalog store.
type StoreOptions struct {
	CachePath     string
	EndpointURL   string
	HTTPClient    *http.Client
	DisableRemote bool
	// Deprecated: ignored until removal at the next breaking release.
	TTL                 time.Duration
	MissRefreshInterval time.Duration
	// Deprecated: ignored. Use RefreshTimeout to bound background requests.
	InitialFetchTimeout time.Duration
	RefreshTimeout      time.Duration
	MinBackoff          time.Duration
	MaxBackoff          time.Duration
	Clock               func() time.Time
}

// RefreshStatus classifies one explicit Refresh outcome.
type RefreshStatus string

const (
	RefreshUpdated     RefreshStatus = "updated"
	RefreshNotModified RefreshStatus = "not_modified"
	RefreshDisabled    RefreshStatus = "disabled"
	RefreshFailed      RefreshStatus = "failed"
)

// RefreshResult reports metadata from a manual catalog refresh.
type RefreshResult struct {
	Status     RefreshStatus
	ModelCount int
	ETag       string
	FetchedAt  time.Time
}

type diskCachePayload struct {
	Version   int                          `json:"version"`
	ETag      string                       `json:"etag,omitempty"`
	FetchedAt time.Time                    `json:"fetched_at"`
	Models    map[string]ModelCapabilities `json:"models"`
}

type refreshCall struct {
	done   chan struct{}
	result RefreshResult
	err    error
}

// Store manages the shared canonical model catalog with on-demand models.dev
// fetching, atomic disk caching, ETag revalidation, singleflight
// deduplication, rate-limited miss refresh, failure backoff, and lightweight
// built-in fallback.
//
// Lookup is strictly offline (memory + lazy one-time disk load) and safe for
// the inference hot path. Only Ensure (selected model) and Refresh (manual)
// perform bounded network requests.
type Store struct {
	cachePath           string
	endpointURL         string
	httpClient          *http.Client
	disableRemote       bool
	missRefreshInterval time.Duration
	refreshTimeout      time.Duration
	minBackoff          time.Duration
	maxBackoff          time.Duration
	now                 func() time.Time

	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	wg              sync.WaitGroup

	mu                  sync.Mutex
	diskLoaded          bool
	closed              bool
	hasRemote           bool
	etag                string
	fetchedAt           time.Time
	remoteModels        map[string]ModelCapabilities
	lastMissRefreshAt   time.Time
	consecutiveFailures int
	backoffUntil        time.Time
	inFlight            *refreshCall
}

// NewStore constructs an isolated runtime model catalog store. It performs no
// network I/O and no background polling on creation.
func NewStore(opts StoreOptions) *Store {
	endpointURL := strings.TrimSpace(opts.EndpointURL)
	if endpointURL == "" {
		endpointURL = DefaultModelsDevURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	missInterval := opts.MissRefreshInterval
	if missInterval <= 0 {
		missInterval = DefaultMissRefreshInterval
	}
	refreshTimeout := opts.RefreshTimeout
	if refreshTimeout <= 0 {
		refreshTimeout = DefaultRefreshTimeout
	}
	minBackoff := opts.MinBackoff
	if minBackoff <= 0 {
		minBackoff = DefaultMinBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Store{
		cachePath:           strings.TrimSpace(opts.CachePath),
		endpointURL:         endpointURL,
		httpClient:          httpClient,
		disableRemote:       opts.DisableRemote,
		missRefreshInterval: missInterval,
		refreshTimeout:      refreshTimeout,
		minBackoff:          minBackoff,
		maxBackoff:          maxBackoff,
		now:                 clock,
		lifecycleCtx:        ctx,
		lifecycleCancel:     cancel,
	}
}

// Close cancels any in-flight background refresh and waits for it to exit.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.lifecycleCancel()
	s.wg.Wait()
	return nil
}

// Lookup resolves model capabilities strictly without network I/O using:
//  1. cached models.dev data (memory or lazy one-time disk load)
//  2. lightweight built-in catalog
//
// Channel-specific specials (ChatGPT reasoning efforts, official Fast modes)
// are applied only when opts.AllowChannelSpecials is true and the match is exact.
func (s *Store) Lookup(modelID string, opts LookupOptions) (ModelCapabilities, bool) {
	key, ok := ResolveCanonicalKey(opts.Channel, opts.API, modelID)
	if !ok {
		return DefaultModelCapabilities(), false
	}
	return s.LookupCanonical(key, opts)
}

// LookupCanonical resolves one already-canonicalized key without network I/O.
func (s *Store) LookupCanonical(key CanonicalKey, opts LookupOptions) (ModelCapabilities, bool) {
	if key.IsZero() {
		return DefaultModelCapabilities(), false
	}
	var (
		remoteCaps  ModelCapabilities
		remoteExact bool
		hasRemote   bool
	)
	if s != nil {
		s.mu.Lock()
		s.loadDiskLocked()
		remoteCaps, remoteExact, hasRemote = s.lookupRemoteLocked(key)
		s.mu.Unlock()
	}

	builtinEntry, builtinExact, hasBuiltin := lookupBuiltin(key)
	switch {
	case hasRemote && remoteExact:
		var exactBuiltin *catalogEntry
		if hasBuiltin && builtinExact {
			exactBuiltin = builtinEntry
		}
		caps := mergeRemoteAndBuiltin(remoteCaps, exactBuiltin)
		caps = applyChannelSpecials(caps, exactBuiltin, opts, true)
		return CloneCapabilities(caps), true
	case hasBuiltin && builtinExact:
		caps := applyChannelSpecials(CloneCapabilities(builtinEntry.ModelCapabilities), builtinEntry, opts, true)
		return CloneCapabilities(caps), true
	case hasRemote:
		var datedBuiltin *catalogEntry
		if hasBuiltin {
			datedBuiltin = builtinEntry
		}
		caps := mergeRemoteAndBuiltin(remoteCaps, datedBuiltin)
		caps = applyChannelSpecials(caps, datedBuiltin, opts, false)
		return CloneCapabilities(caps), true
	case hasBuiltin:
		caps := applyChannelSpecials(CloneCapabilities(builtinEntry.ModelCapabilities), builtinEntry, opts, false)
		return CloneCapabilities(caps), true
	default:
		return DefaultModelCapabilities(), false
	}
}

// OfflineSnapshot fixes the local catalog at the configuration store's
// opening boundary. Refresh replaces whole maps, never mutating published entries.
func (s *Store) OfflineSnapshot() *Store {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDiskLocked()
	view := NewStore(StoreOptions{DisableRemote: true})
	view.diskLoaded, view.remoteModels, view.hasRemote = true, s.remoteModels, s.hasRemote
	return view
}

// HasExact distinguishes a model record from a dated snapshot fallback.
func (s *Store) HasExact(key CanonicalKey) bool {
	if _, ok := lookupBuiltinExact(key); ok {
		return true
	}
	if s == nil || key.IsZero() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadDiskLocked()
	_, ok := s.remoteModels[key.String()]
	return ok
}

// Ensure schedules one shared catalog fetch for missing exact selections.
// Keys stay local. Even callers arriving during a refresh return immediately.
func (s *Store) Ensure(ctx context.Context, keys ...CanonicalKey) {
	if s == nil || s.disableRemote || (ctx != nil && ctx.Err() != nil) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.inFlight != nil {
		return
	}
	now := s.now()
	if now.Before(s.backoffUntil) || (!s.lastMissRefreshAt.IsZero() && now.Sub(s.lastMissRefreshAt) < s.missRefreshInterval) {
		return
	}
	for _, key := range keys {
		if _, ok := lookupBuiltinExact(key); ok || key.IsZero() {
			continue
		}
		s.loadDiskLocked()
		if _, ok := s.remoteModels[key.String()]; ok {
			continue
		}
		s.lastMissRefreshAt = now
		s.startOrJoinFetchLocked()
		return
	}
}

// Refresh forces one conditional models.dev refresh, bypassing miss
// cooldown, and failure backoff while still deduplicating concurrent refreshes.
func (s *Store) Refresh(ctx context.Context) (RefreshResult, error) {
	if s == nil || s.disableRemote {
		return RefreshResult{Status: RefreshDisabled}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RefreshResult{Status: RefreshFailed}, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return RefreshResult{Status: RefreshFailed}, context.Canceled
	}
	s.loadDiskLocked()
	call := s.startOrJoinFetchLocked()
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		return RefreshResult{Status: RefreshFailed}, ctx.Err()
	}
}

func (s *Store) startOrJoinFetchLocked() *refreshCall {
	if s.inFlight != nil {
		return s.inFlight
	}
	call := &refreshCall{done: make(chan struct{})}
	s.inFlight = call
	etag := s.etag
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		res, err := s.runFetch(etag)
		s.mu.Lock()
		if s.inFlight == call {
			s.inFlight = nil
		}
		s.mu.Unlock()
		call.result = res
		call.err = err
		close(call.done)
	}()
	return call
}

func (s *Store) runFetch(etag string) (RefreshResult, error) {
	reqCtx, cancel := context.WithTimeout(s.lifecycleCtx, s.refreshTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.endpointURL, nil)
	if err != nil {
		return s.recordFetchFailure(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", modelsDevUserAgent)
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-None-Match", strings.TrimSpace(etag))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return s.recordFetchFailure(err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		nextETag := strings.TrimSpace(resp.Header.Get("ETag"))
		return s.recordNotModified(nextETag), nil
	case http.StatusOK:
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelsDevBodyBytes+1))
		if readErr != nil {
			return s.recordFetchFailure(readErr)
		}
		if len(body) > maxModelsDevBodyBytes {
			return s.recordFetchFailure(fmt.Errorf("modelcatalog: models.dev payload exceeds %d bytes", maxModelsDevBodyBytes))
		}
		models, parseErr := ParseModelsDevPayload(body)
		if parseErr != nil {
			return s.recordFetchFailure(parseErr)
		}
		nextETag := strings.TrimSpace(resp.Header.Get("ETag"))
		return s.recordUpdated(models, nextETag), nil
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return s.recordFetchFailure(fmt.Errorf("modelcatalog: models.dev HTTP %d", resp.StatusCode))
	}
}

func (s *Store) recordNotModified(nextETag string) RefreshResult {
	s.mu.Lock()
	now := s.now()
	s.fetchedAt = now
	if nextETag != "" {
		s.etag = nextETag
	}
	s.consecutiveFailures = 0
	s.backoffUntil = time.Time{}
	payload := diskCachePayload{
		Version:   modelsDevCacheSchemaVersion,
		ETag:      s.etag,
		FetchedAt: s.fetchedAt,
		Models:    cloneModelMap(s.remoteModels),
	}
	res := RefreshResult{
		Status:     RefreshNotModified,
		ModelCount: len(s.remoteModels),
		ETag:       s.etag,
		FetchedAt:  s.fetchedAt,
	}
	cachePath := s.cachePath
	s.mu.Unlock()

	if cachePath != "" && len(payload.Models) > 0 {
		_ = writeDiskCacheAtomic(cachePath, payload)
	}
	return res
}

func (s *Store) recordUpdated(models map[string]ModelCapabilities, etag string) RefreshResult {
	s.mu.Lock()
	now := s.now()
	s.remoteModels = models
	s.hasRemote = len(models) > 0
	s.fetchedAt = now
	s.etag = etag
	s.consecutiveFailures = 0
	s.backoffUntil = time.Time{}
	payload := diskCachePayload{
		Version:   modelsDevCacheSchemaVersion,
		ETag:      s.etag,
		FetchedAt: s.fetchedAt,
		Models:    cloneModelMap(models),
	}
	res := RefreshResult{
		Status:     RefreshUpdated,
		ModelCount: len(models),
		ETag:       s.etag,
		FetchedAt:  s.fetchedAt,
	}
	cachePath := s.cachePath
	s.mu.Unlock()

	if cachePath != "" {
		_ = writeDiskCacheAtomic(cachePath, payload)
	}
	return res
}

func (s *Store) recordFetchFailure(err error) (RefreshResult, error) {
	s.mu.Lock()
	now := s.now()
	s.lastMissRefreshAt = time.Time{} // Failure backoff governs retries.
	s.consecutiveFailures++
	shift := min(s.consecutiveFailures-1, 10)
	backoff := s.minBackoff << shift
	if backoff <= 0 || backoff > s.maxBackoff {
		backoff = s.maxBackoff
	}
	s.backoffUntil = now.Add(backoff)
	res := RefreshResult{
		Status:     RefreshFailed,
		ModelCount: len(s.remoteModels),
		ETag:       s.etag,
		FetchedAt:  s.fetchedAt,
	}
	s.mu.Unlock()
	return res, err
}

func (s *Store) loadDiskLocked() {
	if s.diskLoaded {
		return
	}
	s.diskLoaded = true
	if s.cachePath == "" {
		return
	}
	raw, err := os.ReadFile(s.cachePath)
	if err != nil {
		return
	}
	var payload diskCachePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	if payload.Version != modelsDevCacheSchemaVersion || len(payload.Models) == 0 {
		return
	}
	normalized := make(map[string]ModelCapabilities, len(payload.Models))
	for k, caps := range payload.Models {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		normalizeModelCapabilitiesReasoning(&caps)
		normalized[key] = CloneCapabilities(caps)
	}
	if len(normalized) == 0 {
		return
	}
	s.remoteModels = normalized
	s.hasRemote = true
	s.etag = strings.TrimSpace(payload.ETag)
	s.fetchedAt = payload.FetchedAt
}

func (s *Store) lookupRemoteLocked(key CanonicalKey) (ModelCapabilities, bool, bool) {
	if !s.hasRemote || key.IsZero() {
		return ModelCapabilities{}, false, false
	}
	if caps, ok := s.remoteModels[key.String()]; ok {
		return CloneCapabilities(caps), true, true
	}
	if base, dated := splitDatedSnapshot(key.Model); dated {
		if caps, ok := s.remoteModels[key.Provider+"/"+base]; ok {
			return CloneCapabilities(caps), false, true
		}
	}
	return ModelCapabilities{}, false, false
}

func writeDiskCacheAtomic(path string, payload diskCachePayload) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".models-dev-cache.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := atomicfile.Replace(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func cloneModelMap(in map[string]ModelCapabilities) map[string]ModelCapabilities {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ModelCapabilities, len(in))
	for k, v := range in {
		out[k] = CloneCapabilities(v)
	}
	return out
}

type modelsDevProvider struct {
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	ID               string                     `json:"id"`
	CanonicalModelID string                     `json:"canonical_model_id"`
	Reasoning        bool                       `json:"reasoning"`
	ReasoningOptions []modelsDevReasoningOption `json:"reasoning_options"`
	ToolCall         bool                       `json:"tool_call"`
	StructuredOutput bool                       `json:"structured_output"`
	Limit            *modelsDevLimit            `json:"limit"`
	Modalities       *modelsDevModalities       `json:"modalities"`
}

type modelsDevLimit struct {
	Context int `json:"context"`
	Input   int `json:"input"`
	Output  int `json:"output"`
}

type modelsDevModalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

type modelsDevReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values"`
}

// ParseModelsDevPayload decodes the public models.dev /api.json document into
// compact canonical "provider/model" entries for trusted canonical vendors.
func ParseModelsDevPayload(raw []byte) (map[string]ModelCapabilities, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("modelcatalog: empty models.dev payload")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("modelcatalog: decode models.dev catalog: %w", err)
	}
	if len(root) == 0 {
		return nil, errors.New("modelcatalog: models.dev payload contains no providers")
	}
	out := make(map[string]ModelCapabilities, 256)
	for rawProvider, providerRaw := range root {
		provider := strings.ToLower(strings.TrimSpace(rawProvider))
		if !IsTrustedCanonicalProvider(provider) {
			continue
		}
		var p modelsDevProvider
		if err := json.Unmarshal(providerRaw, &p); err != nil {
			continue
		}
		for rawModelID, m := range p.Models {
			modelID := strings.ToLower(strings.TrimSpace(rawModelID))
			if modelID == "" {
				modelID = strings.ToLower(strings.TrimSpace(m.ID))
			}
			if modelID == "" {
				continue
			}
			// Skip non-text-output generators (for example image/video-only models).
			if m.Modalities != nil && len(m.Modalities.Output) > 0 && !containsModalityFold(m.Modalities.Output, "text") {
				continue
			}
			caps := convertModelsDevModel(m)
			if caps.ContextWindowTokens <= 0 {
				continue
			}
			out[provider+"/"+modelID] = caps
		}
	}
	if len(out) == 0 {
		return nil, errors.New("modelcatalog: models.dev payload contained no usable canonical models")
	}
	return out, nil
}

func convertModelsDevModel(m modelsDevModel) ModelCapabilities {
	caps := ModelCapabilities{
		SupportsToolCalls:  m.ToolCall,
		SupportsReasoning:  m.Reasoning,
		SupportsJSONOutput: m.StructuredOutput,
		ReasoningMode:      ReasoningModeNone,
	}
	if m.Limit != nil {
		if m.Limit.Context > 0 {
			caps.ContextWindowTokens = m.Limit.Context
		}
		if m.Limit.Input > 0 && (caps.ContextWindowTokens <= 0 || m.Limit.Input <= caps.ContextWindowTokens) {
			caps.MaxInputTokens = m.Limit.Input
		}
		if m.Limit.Output > 0 {
			caps.MaxOutputTokens = m.Limit.Output
		}
	}
	if m.Modalities != nil && m.Modalities.Input != nil {
		caps.ImageInputKnown = true
		caps.AudioInputKnown = true
		caps.SupportsImages = containsModalityFold(m.Modalities.Input, "image")
		caps.SupportsAudio = containsModalityFold(m.Modalities.Input, "audio")
	}
	if m.Reasoning {
		var hasToggle bool
		var efforts []string
		for _, opt := range m.ReasoningOptions {
			switch strings.ToLower(strings.TrimSpace(opt.Type)) {
			case "toggle":
				hasToggle = true
			case "effort":
				efforts = append(efforts, opt.Values...)
			}
		}
		efforts = normalizeReasoningEffortList(efforts)
		switch {
		case hasToggle:
			caps.ReasoningMode = ReasoningModeToggle
			// Toggle mode always exposes "none" implicitly; keep only non-none levels.
			caps.ReasoningEfforts = slices.DeleteFunc(efforts, func(v string) bool { return v == "none" })
		case len(efforts) > 0:
			caps.ReasoningMode = ReasoningModeEffort
			caps.ReasoningEfforts = efforts
		default:
			// Upstream reports reasoning=true without selectable toggle/effort
			// options. Keep SupportsReasoning=true (for output-budget sizing)
			// while keeping ReasoningMode=ReasoningModeNone so Caelis never
			// fabricates ReasoningModeFixed or synthetic effort selectors.
			caps.ReasoningMode = ReasoningModeNone
			caps.ReasoningEfforts = nil
		}
	}
	normalizeModelCapabilitiesReasoning(&caps)
	return caps
}

func containsModalityFold(modalities []string, target string) bool {
	for _, m := range modalities {
		if strings.EqualFold(strings.TrimSpace(m), target) {
			return true
		}
	}
	return false
}
