package runtime

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type autoCompactDecision struct {
	Validate         checkpointValidator
	Release          func()
	Reason           string
	Kind             compactionRecoveryKind
	Usage            compact.UsageSnapshot
	Model            model.LLM
	Request          *model.Request
	SourceThroughSeq uint64
	historyCount     int // positive only for a projected prefix before unsampled input
}

type autoCompactRequiredError struct {
	decision autoCompactDecision
	cause    error
}

func (e *autoCompactRequiredError) Unwrap() error { return e.cause }

func (e *autoCompactRequiredError) Error() string {
	if e == nil {
		return ""
	}
	reason := strings.TrimSpace(e.decision.Reason)
	if reason == "" {
		reason = "context_watermark"
	}
	return fmt.Sprintf("agent-sdk/runtime: auto compact required before model request: %s", reason)
}

func autoCompactRequired(err error) (autoCompactDecision, bool) {
	var required *autoCompactRequiredError
	if !errors.As(err, &required) || required == nil {
		return autoCompactDecision{}, false
	}
	return required.decision, true
}

type autoCompactGatedLLM struct {
	inner            model.LLM
	runtime          *Runtime
	sessionRef       session.SessionRef
	requestAuthority *modelRequestAuthority
}

type autoCompactGatedSearchLLM struct {
	*autoCompactGatedLLM
}

func (l *autoCompactGatedLLM) Name() string {
	if l == nil || l.inner == nil {
		return ""
	}
	return l.inner.Name()
}

func (l *autoCompactGatedLLM) ContextWindowTokens() int {
	if l == nil || l.inner == nil {
		return 0
	}
	if provider, ok := l.inner.(interface{ ContextWindowTokens() int }); ok {
		return provider.ContextWindowTokens()
	}
	return 0
}

func (l *autoCompactGatedLLM) Capabilities() model.Capabilities {
	capabilities, _ := model.CapabilitiesOf(l.inner)
	return capabilities
}

func (l *autoCompactGatedLLM) ProviderName() string {
	if l == nil || l.inner == nil {
		return ""
	}
	if provider, ok := l.inner.(interface{ ProviderName() string }); ok {
		return strings.TrimSpace(provider.ProviderName())
	}
	return ""
}

func (l *autoCompactGatedLLM) WebSearchUnavailableReason() string {
	if l == nil || l.inner == nil {
		return ""
	}
	if reasoner, ok := l.inner.(model.WebSearchAvailability); ok {
		return strings.TrimSpace(reasoner.WebSearchUnavailableReason())
	}
	return ""
}

func (*autoCompactGatedLLM) TracksInvocations() {}

// UsesProviderExecutedTools preserves the actual provider's replay restriction.
func (l *autoCompactGatedLLM) UsesProviderExecutedTools(req *model.Request) bool {
	return model.UsesProviderExecutedTools(l.inner, req)
}

func (l *autoCompactGatedLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if l == nil || l.inner == nil {
			yield(nil, errors.New("model: llm is nil"))
			return
		}
		release := l.requestAuthority.retain()
		defer release()
		if adopted, err := l.adoptReadyIdleCandidate(ctx, req); err != nil {
			yield(nil, err)
			return
		} else if adopted != nil {
			yield(nil, &asyncCompactAdoptedError{checkpoint: adopted})
			return
		}
		decision, err := l.runtime.autoCompactDecisionBeforeModelRequest(ctx, l.sessionRef, l.inner, req)
		// A local budget rejection applies to this assembly. An existing
		// candidate may already cover large tool results before a correction.
		// Only durable adoption can supersede that rejection and force a rebuild.
		var local *compactionFailureError
		if err != nil && (!errors.As(err, &local) || !model.IsContextOverflow(err)) {
			yield(nil, err)
			return
		}
		hard := err != nil || strings.TrimSpace(decision.Reason) != ""
		if adopted, asyncErr := l.asyncCompactionBoundary(ctx, req, hard, false); asyncErr != nil {
			yield(nil, asyncErr)
			return
		} else if adopted != nil {
			yield(nil, &asyncCompactAdoptedError{checkpoint: adopted})
			return
		}
		if err != nil {
			yield(nil, err)
			return
		}
		if hard {
			var cause error
			if decision.Kind == compactionRecoveryKindOverflow {
				cause = &model.ContextOverflowError{Cause: errors.New("rebuilt context remains above the compaction watermark")}
			}
			yield(nil, l.compactionRequired(decision, cause))
			return
		}
		// A new assembly invalidates old completed eligibility even if admission fails.
		l.runtime.clearCompactionRequest(l.sessionRef)
		dispatched := req
		ctx = model.WithInvocationStart(ctx, func(attempt context.Context, in model.Invocation, prepared *model.Request) error {
			dispatched = model.CloneRequest(prepared)
			l.runtime.rememberCompactionRequest(l.sessionRef, l.inner, prepared)
			l.runtime.bindIdleCompactionAttempt(l.sessionRef, in, l.requestAuthority, lifecycleScopeFromContext(attempt).turnID)
			_, err := l.asyncCompactionBoundary(attempt, prepared, false, true)
			return err
		})
		var final *model.Response
		failed := false
		for event, err := range model.Generate(ctx, l.inner, req) {
			if err != nil {
				failed = true
				if model.IsContextOverflow(err) {
					yield(nil, l.compactionRequired(autoCompactDecision{
						Kind: compactionRecoveryKindOverflow, Reason: "model_request_context_overflow",
						Model: l.inner, Request: model.CloneRequest(req), SourceThroughSeq: decision.SourceThroughSeq,
					}, err))
					return
				}
				if decision, compact, decisionErr := l.runtime.autoCompactDecisionAfterModelRequestFailure(ctx, l.sessionRef, l.inner, req, err); decisionErr != nil {
					yield(nil, decisionErr)
					return
				} else if compact {
					yield(nil, l.compactionRequired(decision, nil))
					return
				}
			}
			if event != nil {
				response := event.Response
				if response != nil && response.TurnComplete {
					cloned := *response
					cloned.Message = model.CloneMessage(response.Message)
					final = &cloned
				}
			}
			if !yield(event, err) {
				return
			}
		}
		if !failed && final != nil {
			l.runtime.completeCompactionRequest(l.sessionRef, l.inner, dispatched, final)
		}
	}
}

func (l *autoCompactGatedLLM) compactionRequired(decision autoCompactDecision, cause error) error {
	if a := l.requestAuthority; a != nil {
		decision.Validate = a.validate
		decision.Release = a.retain()
	}
	return &autoCompactRequiredError{decision: decision, cause: cause}
}

func (l *autoCompactGatedSearchLLM) SearchWeb(ctx context.Context, req model.WebSearchRequest) (model.WebSearchResponse, error) {
	if l == nil || l.autoCompactGatedLLM == nil || l.inner == nil {
		return model.WebSearchResponse{}, errors.New("model: llm is nil")
	}
	searcher, ok := l.inner.(model.WebSearcher)
	if !ok {
		return model.WebSearchResponse{}, errors.New("model: web search is unavailable for this provider")
	}
	return searcher.SearchWeb(ctx, req)
}

func (r *Runtime) wrapModelForAutoCompaction(ref session.SessionRef, llm model.LLM, authority *modelRequestAuthority) model.LLM {
	if r == nil || llm == nil || !r.compaction.Enabled {
		return llm
	}
	if _, ok := r.compactor.(compact.ForceEngine); !ok {
		return llm
	}
	switch llm.(type) {
	case *autoCompactGatedLLM, *autoCompactGatedSearchLLM:
		return llm
	}
	wrapped := &autoCompactGatedLLM{
		inner:            llm,
		runtime:          r,
		sessionRef:       session.NormalizeSessionRef(ref),
		requestAuthority: authority,
	}
	if _, ok := llm.(model.WebSearcher); ok {
		return &autoCompactGatedSearchLLM{autoCompactGatedLLM: wrapped}
	}
	return wrapped
}

func (r *Runtime) autoCompactDecisionBeforeModelRequest(
	ctx context.Context,
	ref session.SessionRef,
	llm model.LLM,
	req *model.Request,
) (autoCompactDecision, error) {
	view, ok, err := r.autoCompactModelRequestView(ctx, ref, llm, req)
	if err != nil || !ok {
		return autoCompactDecision{}, err
	}
	decision := autoCompactDecision{
		Model:            llm,
		SourceThroughSeq: view.sourceThroughSeq,
	}
	if view.overflowReplay {
		decision.Kind = compactionRecoveryKindOverflow
		decision.Reason = "model_request_context_overflow"
		decision.Request = model.CloneRequest(req)
		return decision, nil
	}
	trigger := evaluateWatermark(view.usage, r.compaction)
	overBudget := view.usage.TotalTokens > view.usage.EffectiveInputBudget
	// An embedding's static prefix allowance can exceed the final resolved
	// instructions. It can trigger planning, but cannot prove an overflow.
	if overBudget && view.usage.Source == compact.UsageSourceEstimated && view.usage.EstimatedPrefixTokens > 0 {
		overBudget = estimateModelRequestTokens(req) > view.usage.EffectiveInputBudget
	}
	if !trigger.ShouldCompact && !overBudget {
		return decision, nil
	}
	if !view.progress {
		// Before the first answer only history preceding the new input can
		// shrink. Project a complete prefix without the current question.
		prefix, count, err := view.historyBeforeInput(ctx, llm, req)
		if err != nil {
			if !model.IsContextOverflow(err) {
				return decision, err
			}
			if overBudget {
				// This is a local admission failure, not a provider rejection
				// that could be recovered by replaying the same history.
				return decision, &compactionFailureError{cause: err}
			}
			return decision, nil
		}
		decision.historyCount = count
		req = prefix
	} else if !view.eligible {
		if overBudget {
			return decision, &compactionFailureError{cause: noCompactionPrefix("rebuilt request exceeds the effective input budget")}
		}
		return decision, nil
	}
	if overBudget {
		trigger.Reason = "context_limit"
	}
	decision.Reason = modelRequestWatermarkReason(trigger.Reason)
	decision.Kind = compactionRecoveryKindWatermark
	decision.Usage = view.usage
	decision.Request = model.CloneRequest(req)
	return decision, nil
}

func (r *Runtime) autoCompactDecisionAfterModelRequestFailure(
	ctx context.Context,
	ref session.SessionRef,
	llm model.LLM,
	req *model.Request,
	cause error,
) (autoCompactDecision, bool, error) {
	var exhausted *model.RetryExhaustedError
	if !errors.As(cause, &exhausted) {
		return autoCompactDecision{}, false, nil
	}
	view, ok, err := r.autoCompactModelRequestView(ctx, ref, llm, req)
	if err != nil || !ok {
		return autoCompactDecision{}, false, err
	}
	if !view.eligible {
		return autoCompactDecision{}, false, nil
	}
	if !evaluateEmergencyWatermark(view.usage, r.compaction) {
		return autoCompactDecision{}, false, nil
	}
	return autoCompactDecision{
		Reason:           "model_request_retry_exhausted_high_water",
		Kind:             compactionRecoveryKindRetryExhausted,
		Usage:            view.usage,
		Model:            llm,
		Request:          model.CloneRequest(req),
		SourceThroughSeq: view.sourceThroughSeq,
	}, true, nil
}

type autoCompactModelRequestView struct {
	active           session.Session
	events, delta    []*session.Event
	progress         bool
	usage            compact.UsageSnapshot
	sourceThroughSeq uint64
	overflowReplay   bool
	eligible         bool
}

func (r *Runtime) autoCompactModelRequestView(
	ctx context.Context,
	ref session.SessionRef,
	llm model.LLM,
	req *model.Request,
) (autoCompactModelRequestView, bool, error) {
	if r == nil || r.sessions == nil || llm == nil || req == nil || !r.compaction.Enabled {
		return autoCompactModelRequestView{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return autoCompactModelRequestView{}, false, err
	}
	loaded, err := r.loadInvocationSession(ctx, ref, true)
	if err != nil {
		return autoCompactModelRequestView{}, false, err
	}
	events := loaded.Events
	events = mainInvocationEvents(events)
	delta := compact.EventsAfterLatestCompact(events)
	usage, _ := usageForModelRequest(events, llm, req, r.compaction)
	replay := false
	rebuild, _ := ctx.Value(compactionReplayKey{}).(compactionReplay)
	recovering := rebuild.kind == compactionRecoveryKindOverflow
	if recovering && estimateModelRequestTokens(req) > compactionBudget(llm, r.compaction) {
		source, _ := overflowCompactionEvents(events, rebuild.inputs)
		replay = len(compact.EventsAfterLatestCompact(source)) > 0
	}
	progress := autoCompactGateHasModelProgress(delta)
	return autoCompactModelRequestView{
		active: loaded.Session, events: events, delta: delta, progress: progress,
		overflowReplay:   replay,
		usage:            usage,
		sourceThroughSeq: session.LastEventSeq(events),
		eligible:         !recovering && usage.EffectiveInputBudget > 0 && progress,
	}, true, nil
}

// Without model/tool progress, the full request includes unsampled input.
func autoCompactGateHasModelProgress(events []*session.Event) bool {
	start := 0
	for i := len(events) - 1; i >= 0; i-- {
		if session.EventTypeOf(events[i]) == session.EventTypeUser {
			start = i + 1
			break
		}
	}
	for _, event := range events[start:] {
		switch session.EventTypeOf(event) {
		case session.EventTypeAssistant, session.EventTypeToolCall, session.EventTypeToolResult:
			return true
		}
	}
	return false
}

func modelRequestWatermarkReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "context_limit":
		return "model_request_context_limit"
	case "context_watermark":
		return "model_request_context_watermark"
	default:
		return strings.TrimSpace(reason)
	}
}
