package runtime

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func (r *Runtime) adoptAsyncCompaction(ctx context.Context, l *autoCompactGatedLLM, job *asyncCompactJob, boundary ...string) (*session.Event, error) {
	stage := "pre_dispatch"
	if len(boundary) > 0 && boundary[0] != "" {
		stage = boundary[0]
	}
	if ctx.Err() != nil {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", classifyAsyncCancelReason(ctx), stage)
		return nil, ctx.Err()
	}
	if job.guard != session.RuntimeMutationGuard(ctx) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "guard_mismatch", stage)
		return nil, nil
	}
	validator, ok := r.sessions.(session.MutationGuardValidator)
	if !ok {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "missing_guard_validator", stage)
		return nil, nil
	}
	if err := validator.ValidateMutationGuard(ctx, l.sessionRef, job.guard); err != nil {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelWarn, "cancelled", "guard_invalid", stage)
		return nil, err
	}

	adopted, err := r.adoptCompactionCandidate(ctx, l, job, lifecycleScopeFromContext(ctx).turnID, stage)
	if err != nil || adopted == nil {
		return adopted, err
	}
	if err := validator.ValidateMutationGuard(ctx, l.sessionRef, job.guard); err != nil {
		return nil, err
	}
	r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "adopted", "candidate_ready", stage)
	return adopted, nil
}

func (r *Runtime) adoptCompactionCandidate(ctx context.Context, l *autoCompactGatedLLM, job *asyncCompactJob, turnID string, boundary string) (*session.Event, error) {
	data, ok := session.CheckpointDataFromEvent(job.result.CompactEvent)
	delta := compact.EventsAfterLatestCompact(mainInvocationEvents(job.source.Events))
	_, baseData, _ := compact.LatestCompactEvent(job.source.Events)
	if !job.result.Compacted || !ok || data.ContractVersion != compact.CompactContractVersion ||
		data.Revision != baseData.Revision+1 || data.SourceEventCount != len(delta) || data.SourceEventCount != job.coverage.SourceEventCount ||
		data.SummarizedThroughSeq != job.coverage.SummarizedThroughSeq || data.SummarizedThroughID != lastEventID(delta) ||
		data.SummarizedThroughID != job.coverage.SummarizedThroughID ||
		strings.TrimSpace(job.result.CompactText) == "" {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "invalid_candidate", boundary)
		return nil, nil
	}
	release, err := r.acquireSessionWrite(ctx, l.sessionRef)
	if err != nil {
		return nil, err
	}
	defer release()
	loaded, err := r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: l.sessionRef})
	if err != nil {
		return nil, err
	}
	if a := l.requestAuthority; a != nil {
		if a.validate == nil {
			r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", "missing_validator", boundary)
			return nil, nil
		}
		ctx = context.WithValue(ctx, checkpointValidationKey{}, a.validate)
	}
	event := buildCompactEvent(loaded.Session, job.result.CompactText, data)
	event.ID, event.IdempotencyKey = job.id, job.id
	// A revision conflict can add a complete raw tail. Recompute the
	// estimate for the exact source authorized on each append attempt.
	skipReason := ""
	prepare := func(source session.LoadedSession, candidate *session.Event) bool {
		if !job.validSource(source) {
			skipReason = "source_changed"
			return false
		}
		current := mainInvocationEvents(source.Events)
		projected := compact.PromptEventsFromLatestCompact(append(session.CloneEvents(current), candidate))
		if estimatePromptEventsTokens(projected, job.llm) >= estimatePromptEventsTokens(compact.PromptEventsFromLatestCompact(current), job.llm) {
			skipReason = "budget_not_reduced"
			return false
		}
		checkpointBudget(candidate, data, job.llm, job.frozen, projected, r.compaction)
		return true
	}
	if !prepare(loaded, event) {
		r.recordAsyncCompactionDiagnostic(ctx, slog.LevelInfo, "skipped", skipReason, boundary)
		return nil, nil
	}
	persisted, err := r.persistContextArtifact(ctx, &loaded.Session, turnID, event, prepare)
	if err != nil {
		// No adoption, including on an unresolved write outcome. The caller
		// fails this Turn; it must not mint a second checkpoint as a fallback.
		return nil, err
	}

	return persisted, nil
}

func (j *asyncCompactJob) validSource(current session.LoadedSession) bool {
	sourceEvents := mainInvocationEvents(j.source.Events)
	events := mainInvocationEvents(current.Events)
	if len(events) < len(sourceEvents) || !reflect.DeepEqual(j.source.State, current.State) {
		return false
	}
	// State/config/controller changes are conservatively incompatible. Ordinary
	// event append changes only revision, update time and possibly auto-title.
	sourceSession, currentSession := session.CloneSession(j.source.Session), session.CloneSession(current.Session)
	sourceSession.Revision, currentSession.Revision = 0, 0
	sourceSession.UpdatedAt, currentSession.UpdatedAt = time.Time{}, time.Time{}
	sourceSession.Title, currentSession.Title = "", ""
	if !reflect.DeepEqual(sourceSession, currentSession) {
		return false
	}
	prefix, err := requestmeta.Fingerprint(events[:len(sourceEvents)])
	if err != nil || prefix != j.coverage.SourcePrefixHash {
		return false
	}
	var last uint64
	for _, event := range events {
		if event.Seq == 0 || event.Seq <= last {
			return false
		}
		last = event.Seq
	}
	tail := events[len(sourceEvents):]
	for _, event := range tail {
		if compact.IsCompactEvent(event) || event.Seq <= j.coverage.SourceThroughSeq {
			return false
		}
	}
	return asyncToolPairsComplete(tail)
}
