package runtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// AsyncCompactionConfig enables one speculative generation per checkpoint
// window within a Turn. Hosts must await Runner completion before releasing
// the Turn's fence, provider leases or stores, including on Stop.
type AsyncCompactionConfig struct {
	Enabled bool
	// StartRatio is measured against the raw, explicitly known model context
	// window, not the effective input budget. Zero selects 0.65. Invalid values
	// or a threshold at/above the synchronous watermark disable speculation.
	StartRatio float64
	// GenerationTimeout bounds a speculative candidate, defaulting to 600 seconds.
	// A provider that ignores cancellation still holds completion until drained.
	GenerationTimeout time.Duration
	// FallbackTimeout bounds each actual foreground recovery generation. Zero
	// selects 600 seconds. Retry waiting uses the parent context, with no
	// Turn-wide quota. Cancellation still requires producer drain.
	FallbackTimeout time.Duration
}

type asyncCompactScopeKey struct{}

const defaultAsyncCompactionWaitTimeout = 15 * time.Second

// Only the foreground accesses scope fields. The producer publishes its result
// and accounting error by closing done; it never installs a checkpoint.
type asyncCompactScope struct {
	mu           sync.Mutex
	ctx          context.Context
	job          *asyncCompactJob
	release      func()
	draining     bool
	adopting     int
	adoptingDone chan struct{}
}

type asyncCompactJob struct {
	id          string
	source      session.LoadedSession
	coverage    compact.Coverage
	frozen      *model.Request
	baseID      string
	requestHash string
	epoch       string
	llm         model.LLM
	authority   *modelRequestAuthority
	guard       session.MutationGuard
	deadline    time.Time
	cancel      context.CancelFunc
	done        chan struct{}
	result      compact.Result
	err         error
	receiptErr  error
	discarded   bool
}

func asyncScope(ctx context.Context) *asyncCompactScope {
	s, _ := ctx.Value(asyncCompactScopeKey{}).(*asyncCompactScope)
	return s
}

func (s *asyncCompactScope) beginAdoptLocked() {
	if s.adopting == 0 {
		s.adoptingDone = make(chan struct{})
	}
	s.adopting++
}

func (s *asyncCompactScope) endAdopt() {
	s.mu.Lock()
	s.adopting--
	if s.adopting == 0 && s.adoptingDone != nil {
		close(s.adoptingDone)
		s.adoptingDone = nil
	}
	s.mu.Unlock()
}

func (s *asyncCompactScope) waitAdoptions() {
	for {
		s.mu.Lock()
		done := s.adoptingDone
		s.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// recordDrainedCandidateLocked classifies a non-discarded candidate during drain
// or recovery without misreporting an already-finished failure as cancelled.
// Returns true if the candidate is still running (or already discarded) and
// requires cancel+drain before reading receiptErr.
func (s *asyncCompactScope) recordDrainedCandidateLocked(r *Runtime, boundary, cancelReason, unadoptedReason string) bool {
	job := s.job
	if job == nil {
		return false
	}
	if job.discarded {
		return true
	}
	select {
	case <-job.done:
		job.discarded = true
		if job.err != nil {
			if errors.Is(job.err, context.Canceled) {
				r.recordAsyncCompactionDiagnostic(s.ctx, slog.LevelWarn, "cancelled", "generation_canceled", boundary)
			} else {
				r.recordAsyncCompactionDiagnostic(s.ctx, slog.LevelInfo, "skipped", classifyCompactionErrorReason(job.err), boundary)
			}
		} else {
			r.recordAsyncCompactionDiagnostic(s.ctx, slog.LevelInfo, "skipped", unadoptedReason, boundary)
		}
		return false
	default:
		job.discarded = true
		r.recordAsyncCompactionDiagnostic(s.ctx, slog.LevelWarn, "cancelled", cancelReason, boundary)
		return true
	}
}

func (s *asyncCompactScope) drain(r *Runtime) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.draining = true
	job := s.job
	shouldCancel := s.recordDrainedCandidateLocked(r, "turn_end", "turn_drain", "turn_drain_unadopted")
	release := s.release
	s.release = nil
	s.mu.Unlock()

	var err error
	if job != nil {
		if shouldCancel {
			job.cancel()
		}
		<-job.done
		err = job.receiptErr
	}
	s.waitAdoptions()
	if release != nil {
		release()
	}
	return err
}

// drainInFlight ensures any still-running background generation is canceled and
// drained before canonical final reply commit. An already-completed candidate
// has no live producer and is retained for turn-end or late-steering adoption.
func (s *asyncCompactScope) drainInFlight(r *Runtime) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == nil {
		return nil
	}
	select {
	case <-s.job.done:
		return s.job.receiptErr
	default:
	}
	if !s.job.discarded {
		r.recordAsyncCompactionDiagnostic(s.ctx, slog.LevelWarn, "cancelled", "turn_end_in_flight", "turn_end")
	}
	return s.cancelCandidate()
}

// adoptCompletedAtTurnEnd non-blockingly claims an already-finished candidate
// under s.mu, then persists and publishes outside the lock under the owning
// Turn's original fence before final drain. It never waits on an in-flight
// generation, never starts new work, and never fails a completed Turn merely
// because configuration advanced while the final reply finished.
func (s *asyncCompactScope) adoptCompletedAtTurnEnd(ctx context.Context, r *Runtime, ref session.SessionRef, sink *runner) error {
	if s == nil {
		return nil
	}
	var (
		claimed          *asyncCompactJob
		releaseAuthority func()
		receiptErr       error
	)
	s.mu.Lock()
	job := s.job
	if !s.draining && job != nil && !job.discarded {
		select {
		case <-job.done:
			switch {
			case job.receiptErr != nil:
				job.discarded = true
				receiptErr = job.receiptErr
			case job.err != nil:
				job.discarded = true
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", classifyCompactionErrorReason(job.err), "turn_end")
			case ctx.Err() != nil:
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", classifyAsyncCancelReason(ctx), "turn_end")
			case job.guard != session.RuntimeMutationGuard(ctx):
				job.discarded = true
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "guard_mismatch", "turn_end")
			default:
				job.discarded = true
				claimed = job
				releaseAuthority = job.authority.retain()
				s.beginAdoptLocked()
			}
		default:
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "turn_end_pending", "turn_end")
		}
	}
	s.mu.Unlock()
	if receiptErr != nil {
		return receiptErr
	}
	if claimed == nil {
		return nil
	}
	defer s.endAdopt()
	defer releaseAuthority()

	l := &autoCompactGatedLLM{runtime: r, sessionRef: ref, inner: claimed.llm, requestAuthority: claimed.authority}
	adopted, err := r.adoptAsyncCompaction(ctx, l, claimed, "turn_end")
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrModelRequestSnapshotStale):
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "stale_authority", "turn_end")
			return nil
		case errors.Is(err, session.ErrRevisionConflict):
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "revision_conflict", "turn_end")
			return nil
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", classifyAsyncCancelReason(ctx), "turn_end")
			return nil
		default:
			return err
		}
	}
	if adopted != nil {
		r.publishCompactCompletion(sink, adopted)
	}
	return nil
}

// Called with the scope lock held. Cancellation alone does not establish that
// the provider and its usage receipt have settled.
func (s *asyncCompactScope) cancelCandidate() error {
	if s.job == nil {
		return nil
	}
	s.job.discarded = true
	s.job.cancel()
	<-s.job.done
	return s.job.receiptErr
}

type asyncCompactAdoptedError struct{ checkpoint *session.Event }

func (*asyncCompactAdoptedError) Error() string {
	return "runtime: rebuild after durable async compaction"
}

// A pre-dispatch boundary can adopt a checkpoint and ask the Run loop to
// rebuild from durable history. Launch only after actual attempt admission.
func (l *autoCompactGatedLLM) asyncCompactionBoundary(ctx context.Context, req *model.Request, hard, dispatch bool) (*session.Event, error) {
	r := l.runtime
	s := asyncScope(ctx)
	if !r.compaction.Async.Enabled || s == nil {
		return nil, nil
	}
	s.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.Unlock()
		}
	}
	defer unlock()
	if s.draining {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	epoch := "static"
	if l.requestAuthority != nil {
		epoch = l.requestAuthority.epoch
	}
	requestHash, err := asyncRequestFingerprint(req)
	if err != nil {
		return nil, err
	}
	boundary := "pre_dispatch"
	if hard {
		boundary = "hard_watermark"
	}
	fallbackReason := ""
	if job := s.job; job != nil && !dispatch {
		if !job.discarded {
			switch {
			case job.epoch != epoch:
				job.discarded = true
				job.cancel()
				fallbackReason = "epoch_changed"
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", "epoch_changed", boundary)
			case !sameCompactionModel(job.llm, l.inner):
				job.discarded = true
				job.cancel()
				fallbackReason = "model_changed"
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", "model_changed", boundary)
			case job.requestHash != requestHash:
				job.discarded = true
				job.cancel()
				fallbackReason = "request_changed"
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", "request_changed", boundary)
			}
		} else {
			fallbackReason = "candidate_discarded"
		}
		if hard && !job.discarded {
			switch {
			case req.Source == nil:
				fallbackReason = "unbound_source"
			case job.guard != session.RuntimeMutationGuard(ctx):
				fallbackReason = "guard_mismatch"
			default:
				// Wait up to defaultAsyncCompactionWaitTimeout (or a shorter
				// generation/provider timeout or remaining deadline) so a
				// healthy candidate is reused instead of triggering duplicate
				// synchronous compaction, while remaining immediately cancelable.
				if timedOut, waitErr := r.waitForAsyncCandidate(ctx, job, l.inner); waitErr != nil {
					r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", classifyAsyncCancelReason(ctx), boundary)
					return nil, waitErr
				} else if timedOut {
					select {
					case <-job.done:
					default:
						job.discarded = true
						job.cancel()
						fallbackReason = "wait_timeout"
						r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", "wait_timeout", boundary)
					}
				}
			}
		}
		var (
			claimed          *asyncCompactJob
			releaseAuthority func()
		)
		select {
		case <-job.done:
			if job.receiptErr != nil {
				return nil, job.receiptErr
			}
			if !job.discarded && job.err == nil {
				job.discarded = true // exactly one adoption claim
				claimed = job
				releaseAuthority = job.authority.retain()
				s.beginAdoptLocked()
			} else if !job.discarded && job.err != nil {
				job.discarded = true
				reason := classifyCompactionErrorReason(job.err)
				fallbackReason = reason
				r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "skipped", reason, boundary)
			}
		default:
		}
		if claimed != nil {
			// Persist outside s.mu while holding the claimed authority lease
			// and preventing concurrent drain from releasing before commit ends.
			unlock()
			adopted, adoptErr := func() (*session.Event, error) {
				defer s.endAdopt()
				defer releaseAuthority()
				return r.adoptAsyncCompaction(ctx, l, claimed, boundary)
			}()
			if adoptErr != nil || adopted != nil {
				return adopted, adoptErr
			}
			if !hard {
				return nil, nil
			}
			s.mu.Lock()
			locked = true
			fallbackReason = "adoption_skipped"
		}
	}
	if hard {
		if s.job != nil {
			if fallbackReason == "" {
				fallbackReason = "candidate_unavailable"
			}
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "fallback", fallbackReason, boundary)
		}
		// Drain before foreground recovery takes the provider lease.
		return nil, s.cancelCandidate()
	}
	if !dispatch {
		return nil, nil
	}
	if s.job != nil && !s.job.discarded {
		return nil, nil
	}
	if req.Source == nil {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "unbound_source", "dispatch")
		return nil, nil
	}
	if !compactionPrefixSafe(req.Messages) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "prefix_unsafe", "dispatch")
		return nil, nil
	}
	messagesHash, err := requestmeta.Fingerprint(req.Messages)
	if err != nil || messagesHash != req.Source.MessagesHash {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "messages_hash_mismatch", "dispatch")
		return nil, nil
	}
	if l.requestAuthority != nil && l.requestAuthority.validate == nil {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "missing_validator", "dispatch")
		return nil, nil
	}
	provider, modelName := compactionModelIdentity(l.inner)
	if provider == "" || modelName == "" {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "missing_model_identity", "dispatch")
		return nil, nil
	}
	guard := session.RuntimeMutationGuard(ctx)
	if guard.Authority != session.MutationAuthorityRuntime || guard.FenceID == "" || epoch == "" {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "invalid_guard", "dispatch")
		return nil, nil
	}
	validator, ok := r.sessions.(session.MutationGuardValidator)
	if !ok {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "missing_guard_validator", "dispatch")
		return nil, nil
	}
	if err := validator.ValidateMutationGuard(ctx, l.sessionRef, guard); err != nil {
		return nil, err
	}
	windowProvider, ok := l.inner.(compact.ContextWindowProvider)
	if !ok || windowProvider.ContextWindowTokens() <= 0 {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "unknown_context_window", "dispatch")
		return nil, nil
	}
	window, err := r.loadInvocationSession(ctx, l.sessionRef, true)
	if err != nil {
		return nil, err
	}
	loaded := window.LoadedSession
	if window.Prefix != nil {
		if session.LastEventSeq(window.Events) == req.Source.SourceThroughSeq && !l.asyncThresholdMet(window.Events, req, windowProvider.ContextWindowTokens()) {
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "below_threshold", "dispatch")
			return nil, nil
		}
		// Source proof, retained mail and adoption all require the
		// original prefix, even when another event arrived mid-assembly.
		loaded, err = r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: l.sessionRef})
	}
	if err != nil {
		return nil, err
	}
	events := mainInvocationEvents(loaded.Events)
	cut := 0
	for cut < len(events) && events[cut].Seq <= req.Source.SourceThroughSeq {
		cut++
	}
	events = events[:cut]
	prefix, err := requestmeta.Fingerprint(events)
	if err != nil || prefix != req.Source.SourcePrefixHash || session.LastEventSeq(events) != req.Source.SourceThroughSeq {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "source_prefix_mismatch", "dispatch")
		return nil, nil
	}
	baseID := ""
	if base, _, ok := compact.LatestCompactEvent(events); ok {
		baseID = base.ID
	}
	if s.job != nil {
		if s.job.baseID == baseID {
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "already_speculated", "dispatch")
			return nil, nil
		}
		select {
		case <-s.job.done:
			if s.job.receiptErr != nil {
				return nil, s.job.receiptErr
			}
		default:
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "previous_job_draining", "dispatch")
			return nil, nil
		}
	}
	delta := compact.EventsAfterLatestCompact(events)
	if len(delta) == 0 || !autoCompactGateHasModelProgress(delta) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "no_progress", "dispatch")
		return nil, nil
	}
	if !asyncToolPairsComplete(compact.PromptEventsFromLatestCompact(events)) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "incomplete_tool_pairs", "dispatch")
		return nil, nil
	}
	if !l.asyncThresholdMet(events, req, windowProvider.ContextWindowTokens()) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "below_threshold", "dispatch")
		return nil, nil
	}
	frozen := model.CloneRequest(req)
	frozenHash, err := requestmeta.Fingerprint(frozen)
	if err != nil {
		return nil, nil
	}
	coverage := compact.Coverage{
		SourceThroughSeq:     req.Source.SourceThroughSeq,
		SummarizedThroughSeq: session.LastEventSeq(delta), SummarizedThroughID: lastEventID(delta),
		SourceEventCount: len(delta), SourcePrefixHash: prefix, FrozenRequestHash: frozenHash,
	}
	loaded.Events = session.CloneEvents(events)
	timeout := r.asyncCompactionGenerationTimeout(l.inner)
	// Root at the Turn, not the request's ephemeral accounting/admission context.
	jobCtx, cancel := context.WithTimeout(s.ctx, timeout)
	deadline, _ := jobCtx.Deadline()
	job := &asyncCompactJob{
		id: r.nextID("async-compact", nil), source: loaded, coverage: coverage, frozen: frozen,
		baseID: baseID, requestHash: requestHash, epoch: epoch, llm: l.inner, authority: l.requestAuthority,
		guard: guard, deadline: deadline, cancel: cancel, done: make(chan struct{}),
	}
	if s.release != nil {
		s.release()
	}
	s.job = job
	s.release = l.requestAuthority.retain()
	go func() {
		defer close(job.done)
		defer cancel()
		records := &compactionInvocations{}
		generationCtx := records.context(jobCtx)
		generationCtx = model.WithInvocationAdmission(generationCtx, func(ctx context.Context, _ *model.Request) error {
			return validator.ValidateMutationGuard(ctx, l.sessionRef, guard)
		})
		if a := l.requestAuthority; a != nil && a.admit != nil {
			generationCtx = model.WithInvocationAdmission(generationCtx, func(ctx context.Context, _ *model.Request) error {
				return a.admit(ctx, agent.ModelRequestAdmission{RequestID: r.nextID("compact-request", nil)})
			})
		}
		job.result, job.err = r.compactor.(compact.ForceEngine).Force(generationCtx, compact.Request{
			Session: loaded.Session, Events: session.CloneEvents(job.source.Events),
			Model: l.inner, ServiceTier: job.frozen.ServiceTier,
			InContextRequest: job.frozen, Coverage: &job.coverage,
		}, "async_candidate")
		active := loaded.Session
		job.receiptErr = r.persistCompactionInvocations(jobCtx, &active, lifecycleScopeFromContext(s.ctx).turnID, records)
	}()
	return nil, nil
}

func (r *Runtime) waitForAsyncCandidate(ctx context.Context, job *asyncCompactJob, llm model.LLM) (timedOut bool, err error) {
	select {
	case <-job.done:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	default:
	}
	wait := r.asyncCompactionWaitTimeout(job, llm)
	if wait <= 0 {
		return true, nil
	}
	timer := time.NewTimer(wait)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()
	select {
	case <-job.done:
		return false, nil
	case <-timer.C:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (r *Runtime) asyncCompactionGenerationTimeout(llm model.LLM) time.Duration {
	if r != nil && r.compaction.Async.GenerationTimeout > 0 {
		return r.compaction.Async.GenerationTimeout
	}
	if provider, ok := llm.(interface{ RequestTimeout() time.Duration }); ok && provider.RequestTimeout() > 0 {
		return provider.RequestTimeout()
	}
	return model.DefaultRequestTimeout
}

func (r *Runtime) asyncCompactionWaitTimeout(job *asyncCompactJob, llm model.LLM) time.Duration {
	timeout := defaultAsyncCompactionWaitTimeout
	if genTimeout := r.asyncCompactionGenerationTimeout(llm); genTimeout > 0 && genTimeout < timeout {
		timeout = genTimeout
	}
	if job != nil && !job.deadline.IsZero() {
		remaining := time.Until(job.deadline)
		if remaining <= 0 {
			return 0
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	return timeout
}

func (s *asyncCompactScope) beforeRecovery(r *Runtime) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	job := s.job
	shouldCancel := s.recordDrainedCandidateLocked(r, "recovery", "before_recovery", "before_recovery_unadopted")
	s.mu.Unlock()

	var err error
	if job != nil {
		if shouldCancel {
			job.cancel()
		}
		<-job.done
		err = job.receiptErr
	}
	s.waitAdoptions()
	return err
}

// recordAsyncCompactionDiagnostic emits fixed, content-free classifications
// through the existing Runtime diagnostics sink.
func (r *Runtime) recordAsyncCompactionDiagnostic(ctx context.Context, level slog.Level, outcome, reason, boundary string) {
	if r == nil || r.diagnostics == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !r.diagnostics.Enabled(ctx, level) {
		return
	}
	r.diagnostics.LogAttrs(ctx, level, "async compaction",
		slog.String("component", "async_compaction"),
		slog.String("outcome", outcome),
		slog.String("reason", reason),
		slog.String("boundary", boundary),
	)
}

func classifyAsyncCancelReason(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), sdkctx.ErrGenerationSteered) {
		return "steered"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "context_deadline"
	}
	return "context_canceled"
}

func classifyCompactionErrorReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "generation_timeout"
	case errors.Is(err, context.Canceled):
		return "generation_canceled"
	case errors.Is(err, errCompactionToolRequest):
		return "tool_request"
	case errors.Is(err, errCompactionTruncated):
		return "truncated"
	case errors.Is(err, errCompactionFiltered):
		return "filtered"
	case errors.Is(err, errCompactionRefused):
		return "refused"
	case errors.Is(err, errCompactionIncomplete):
		return "incomplete"
	case errors.Is(err, errCompactionUnusableOutput):
		return "unusable_output"
	case model.IsContextOverflow(err):
		return "context_overflow"
	default:
		return "generation_failed"
	}
}

func (r *Runtime) compactionRequestContext(ctx context.Context) context.Context {
	return model.WithRequestAttemptTimeout(ctx, r.compaction.Async.FallbackTimeout)
}

func asyncRequestFingerprint(req *model.Request) (string, error) {
	prefix := model.CloneRequest(req)
	prefix.Messages = nil
	// Unlike the usage estimate's media-stripped hash this binds exact bytes,
	// schema, reasoning, service tier, and output shape.
	return requestmeta.Fingerprint(prefix)
}

// No pair may straddle the coverage cut. A standalone/unknown result or an
// incomplete batch is conservatively ineligible; no synthetic results are made.
func asyncToolPairsComplete(events []*session.Event) bool {
	pending := map[string]bool{}
	for _, event := range events {
		switch session.EventTypeOf(event) {
		case session.EventTypeToolCall:
			if event.Tool == nil || event.Tool.ID == "" || pending[event.Tool.ID] {
				return false
			}
			pending[event.Tool.ID] = true
		case session.EventTypeToolResult:
			if event.Tool == nil || !pending[event.Tool.ID] {
				return false
			}
			delete(pending, event.Tool.ID)
		}
	}
	return len(pending) == 0
}

// Only a real candidate requires reading and freezing the entire sampled
// source. A cheap negative decision is valid only at the exact same cut.
func (l *autoCompactGatedLLM) asyncThresholdMet(events []*session.Event, req *model.Request, limit int) bool {
	usage, _ := usageForModelRequest(events, l.inner, req, l.runtime.compaction)
	ratio := l.runtime.compaction.Async.StartRatio
	if ratio == 0 {
		ratio = .65
	}
	threshold := ratio * float64(limit)
	probe := usage
	probe.TotalTokens = int(threshold) + 1
	if !(ratio > 0 && ratio < 1) || evaluateWatermark(probe, l.runtime.compaction).ShouldCompact || float64(usage.TotalTokens) < threshold {
		return false
	}
	return true
}
