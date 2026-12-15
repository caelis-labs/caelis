package runtime

import (
	"context"
	"errors"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// Model assembly can use the checkpoint window plus its full source hash.
// Compaction and edits that inspect original events still read them in full.
func (r *Runtime) loadInvocationSession(ctx context.Context, ref session.SessionRef, allowWindow bool) (session.InvocationWindow, error) {
	if reader, ok := r.sessions.(session.InvocationSessionReader); ok && allowWindow {
		return reader.LoadInvocationSession(ctx, ref)
	}
	loaded, err := r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref})
	return session.InvocationWindow{LoadedSession: loaded}, err
}

func (r *Runtime) prepareInvocationContext(
	ctx context.Context,
	ref session.SessionRef,
	turnID string,
	req agent.RunRequest,
	pendingInputs []*session.Event,
	sink *runner,
) (invocationContext, error) {
	if err := r.recoverRuntimeState(ctx, ref); err != nil {
		return invocationContext{}, err
	}
	release, err := r.acquireSessionWrite(ctx, ref)
	if err != nil {
		return invocationContext{}, err
	}
	defer release()
	builtin, ok := r.compactor.(*codexStyleCompactor)
	allowWindow := ok && len(r.hooks.ModelPrepare) == 0
	window, err := r.loadInvocationSession(ctx, ref, allowWindow)
	_, rebuilding := ctx.Value(compactionReplayKey{}).(compactionReplay)
	if err == nil && window.Prefix != nil && req.AgentSpec.ResolveModelRequest == nil && !rebuilding {
		// A static model also estimates only the prompt. Reload the
		// complete source before generation, including its retention and
		// conflict checks. The full cut gets its own watermark decision.
		_, decision := builtin.planPreparation(compact.Request{
			Session: window.Session, Events: window.Events, PendingEvents: pendingEventsForCompaction(pendingInputs),
			Model: req.AgentSpec.Model, ServiceTier: req.AgentSpec.Request.ServiceTier,
		})
		if decision.ShouldCompact {
			window, err = r.loadInvocationSession(ctx, ref, false)
		}
	}
	loaded := window.LoadedSession
	if err != nil {
		return invocationContext{}, err
	}
	events := mainInvocationEvents(loaded.Events)
	state := loaded.State
	if state == nil {
		state = map[string]any{}
	}
	if window.Prefix != nil || req.AgentSpec.ResolveModelRequest != nil || rebuilding {
		// Resolve dynamic configuration and measure rebuilt context at
		// the request boundary, with the protected current input already present.
		return invocationContext{
			PromptEvents: compact.PromptEventsFromLatestCompact(events),
			SourceEvents: events,
			Prefix:       window.Prefix,
			State:        state,
		}, nil
	}
	records := &compactionInvocations{}
	compactCtx := records.context(r.withCompactActivity(r.compactionRequestContext(ctx), loaded.Session, turnID, sink))
	result, err := r.compactor.Prepare(compactCtx, compact.Request{
		Session: loaded.Session, Events: events, PendingEvents: pendingEventsForCompaction(pendingInputs),
		Model: req.AgentSpec.Model, ServiceTier: req.AgentSpec.Request.ServiceTier,
		Assemble: func() (*model.Request, error) {
			_, request, _, release, err := r.assembleCompactionRequest(compactCtx, loaded, req, turnID)
			if release != nil {
				defer release()
			}
			return request, err
		},
	})
	err = errors.Join(err, r.persistCompactionInvocations(ctx, &loaded.Session, turnID, records))
	if err != nil {
		return invocationContext{}, &compactionFailureError{cause: err}
	}
	if result.Compacted && result.CompactEvent != nil {
		persisted, appendErr := r.persistCompactionArtifacts(ctx, &loaded.Session, loaded, turnID, result)
		if appendErr != nil {
			return invocationContext{}, &compactionFailureError{cause: appendErr}
		}
		sourceEvents := append(session.CloneEvents(events), persisted)
		return invocationContext{
			PromptEvents: compact.PromptEventsFromLatestCompact(sourceEvents),
			SourceEvents: sourceEvents,
			State:        state,
			LiveCompact:  persisted,
		}, nil
	}
	return invocationContext{
		PromptEvents: result.PromptEvents,
		SourceEvents: events,
		Prefix:       window.Prefix,
		State:        state,
	}, nil
}

type invocationContext struct {
	Prefix       *session.InvocationPrefix
	SourceEvents []*session.Event
	PromptEvents []*session.Event
	State        map[string]any
	LiveCompact  *session.Event
}

type CompactRequest struct {
	// AgentSpec supplies the ordinary Chat assembly for a manual checkpoint.
	AgentSpec agent.AgentSpec
	// Validate holds the caller snapshot authority through the checkpoint append.
	// It must not admit requests or hold guards during summary generation.
	Validate   func(context.Context) (func(), error)
	SessionRef session.SessionRef
	// ExpectedRevision is checked after this compaction is admitted to the
	// Runtime's Session write queue. Nil accepts the latest admitted revision.
	ExpectedRevision *uint64
	Model            model.LLM
	ServiceTier      model.ServiceTier
	Trigger          string
}

type CompactResult struct {
	// Session is the admitted Session snapshot, advanced to the committed
	// revision when Compacted is true.
	Session   session.Session
	Compacted bool
	Event     *session.Event
}

func (r *Runtime) Compact(ctx context.Context, req CompactRequest) (CompactResult, error) {
	if r == nil {
		return CompactResult{}, errors.New("agent-sdk/runtime: runtime is unavailable")
	}
	ctx = context.WithValue(ctx, checkpointValidationKey{}, req.Validate)
	ref := session.NormalizeSessionRef(req.SessionRef)
	if err := r.recoverRuntimeState(ctx, ref); err != nil {
		return CompactResult{}, err
	}
	release, err := r.acquireSessionWrite(ctx, ref)
	if err != nil {
		return CompactResult{}, err
	}
	defer release()
	loaded, err := r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref})
	if err != nil {
		return CompactResult{}, err
	}
	activeSession := loaded.Session
	if err := session.CheckExpectedRevision(activeSession, req.ExpectedRevision); err != nil {
		return CompactResult{Session: activeSession}, err
	}
	events := mainInvocationEvents(loaded.Events)
	forceCompactor, ok := r.compactor.(compact.ForceEngine)
	if !ok {
		return CompactResult{}, errors.New("agent-sdk/runtime: compactor does not support forced compaction")
	}
	scope := lifecycleScopeFromContext(ctx)
	scope.sessionRef = ref
	records := &compactionInvocations{}
	compactCtx := records.context(withLifecycleScope(r.compactionRequestContext(ctx), scope))
	modelRequest := compact.Request{Session: activeSession, Events: events, Model: req.Model, ServiceTier: req.ServiceTier}
	if _, builtin := r.compactor.(*codexStyleCompactor); builtin && len(compact.EventsAfterLatestCompact(events)) != 0 {
		reader, _ := r.sessions.(model.AttachmentReader)
		writer, _ := r.sessions.(model.AttachmentWriter)
		compactCtx = model.WithImageAttachments(compactCtx, ref.SessionID, reader, writer, r.imageCache)
		spec := req.AgentSpec
		if spec.Model == nil {
			spec.Model = req.Model
			spec.Request.ServiceTier = req.ServiceTier
		}
		llm, request, validate, release, err := r.assembleCompactionRequest(compactCtx, loaded, agent.RunRequest{AgentSpec: spec}, "")
		if err != nil {
			return CompactResult{Session: activeSession}, err
		}
		if release != nil {
			defer release()
		}
		if validate != nil && req.Validate == nil {
			compactCtx = context.WithValue(compactCtx, checkpointValidationKey{}, validate)
		}
		modelRequest.Model, modelRequest.InContextRequest = llm, request
		modelRequest.ServiceTier = request.ServiceTier
	}
	var result compact.Result
	var persisted *session.Event
	err = r.traceOperation(compactCtx, r.lifecycleEvent(compactCtx, agent.LifecycleCompact, "", ""), func(callCtx context.Context) error {
		var compactErr error
		result, compactErr = forceCompactor.Force(callCtx, modelRequest, req.Trigger)
		compactErr = errors.Join(compactErr, r.persistCompactionInvocations(callCtx, &activeSession, "", records))
		if compactErr != nil || !result.Compacted {
			return compactErr
		}
		if result.CompactEvent == nil {
			return errors.New("agent-sdk/runtime: compact event is required")
		}
		persisted, compactErr = r.persistCompactionArtifacts(
			callCtx,
			&activeSession,
			loaded,
			"",
			result,
		)
		return compactErr
	})
	if err != nil {
		return CompactResult{Session: activeSession}, err
	}
	out := CompactResult{
		Session:   activeSession,
		Compacted: persisted != nil,
	}
	if persisted != nil {
		out.Event = persisted
		out.Session.Revision = activeSession.Revision + 1
		if !persisted.Time.IsZero() {
			out.Session.UpdatedAt = persisted.Time
		}
	}
	return out, nil
}

func (r *Runtime) compactAfterOverflow(
	ctx context.Context,
	ref session.SessionRef,
	turnID string,
	req agent.RunRequest,
	decision autoCompactDecision,
	currentTurnInputs []*session.Event,
	cause error,
	sink *runner,
) (compactionProgress, bool, error) {
	return r.compactAndNotify(ctx, ref, turnID, sink, func(compactCtx context.Context, current session.Session, events []*session.Event, state map[string]any) (compact.Result, error) {
		sourceEvents, pendingEvents := overflowCompactionEvents(events, currentTurnInputs)
		llm, request := decision.Model, decision.Request
		if llm == nil {
			llm = req.AgentSpec.Model
		}
		tier := req.AgentSpec.Request.ServiceTier
		if request != nil {
			tier = request.ServiceTier
		}
		if _, builtin := r.compactor.(*codexStyleCompactor); builtin && request == nil {
			var release func()
			var err error
			llm, request, _, release, err = r.assembleCompactionRequest(compactCtx, session.LoadedSession{Session: current, Events: events, State: state}, req, turnID)
			if release != nil {
				defer release()
			}
			if err != nil {
				return compact.Result{}, err
			}
		}
		return r.compactor.CompactOnOverflow(compactCtx, compact.Request{
			Session: current, Events: sourceEvents, PendingEvents: pendingEvents,
			Model: llm, ServiceTier: tier, InContextRequest: request,
		}, cause)
	})
}

func overflowCompactionEvents(events []*session.Event, currentTurnInputs []*session.Event) ([]*session.Event, []*session.Event) {
	if len(currentTurnInputs) == 0 {
		return events, nil
	}
	delta := compact.EventsAfterLatestCompact(events)
	for index, event := range delta {
		if overflowInputMatches(event, currentTurnInputs[0]) {
			// Checkpoints may be physically appended after their uncovered tail.
			// Keep the existing overlay and replay the current Turn verbatim.
			source := delta[:index]
			source = append(compact.LatestCompactBase(events), source...)
			return source, delta[index:]
		}
	}
	// A preceding checkpoint can already cover this Turn's input.
	for _, event := range events {
		if overflowInputMatches(event, currentTurnInputs[0]) {
			return events, nil
		}
	}
	return events, currentTurnInputs
}

func overflowInputMatches(event, want *session.Event) bool {
	if event == nil || want == nil {
		return false
	}
	if key := strings.TrimSpace(want.IdempotencyKey); key != "" && strings.TrimSpace(event.IdempotencyKey) == key {
		return true
	}
	id := strings.TrimSpace(want.ID)
	return id != "" && strings.TrimSpace(event.ID) == id
}

func (r *Runtime) compactAfterModelRequestWatermark(
	ctx context.Context,
	ref session.SessionRef,
	turnID string,
	decision autoCompactDecision,
	sink *runner,
) (compactionProgress, bool, error) {
	forceCompactor, ok := r.compactor.(compact.ForceEngine)
	if !ok {
		return compactionProgress{}, false, errors.New("agent-sdk/runtime: compactor does not support forced model-request compaction")
	}
	trigger := strings.TrimSpace(decision.Reason)
	if trigger == "" {
		trigger = "model_request_context_watermark"
	}
	return r.compactAndNotify(ctx, ref, turnID, sink, func(compactCtx context.Context, current session.Session, events []*session.Event, state map[string]any) (compact.Result, error) {
		inContext := model.CloneRequest(decision.Request)
		serviceTier := model.ServiceTier("")
		if inContext != nil {
			serviceTier = inContext.ServiceTier
		}
		var pending []*session.Event
		if cut := decision.historyCount; cut > 0 {
			delta := compact.EventsAfterLatestCompact(events)
			if cut >= len(delta) || session.LastEventSeq(events) != decision.SourceThroughSeq {
				return compact.Result{}, errors.New("agent-sdk/runtime: history changed before model-request compaction")
			}
			pending = delta[cut:]
			events = append(compact.LatestCompactBase(events), delta[:cut]...)
		}
		return forceCompactor.Force(compactCtx, compact.Request{
			Session:          current,
			Events:           events,
			PendingEvents:    pending,
			Model:            decision.Model,
			ServiceTier:      serviceTier,
			InContextRequest: inContext,
		}, trigger)
	})
}

func (r *Runtime) compactAndNotify(
	ctx context.Context,
	ref session.SessionRef,
	turnID string,
	sink *runner,
	compactFn func(context.Context, session.Session, []*session.Event, map[string]any) (compact.Result, error),
) (compactionProgress, bool, error) {
	if compactFn == nil {
		return compactionProgress{}, false, errors.New("agent-sdk/runtime: compact function is required")
	}
	release, err := r.acquireSessionWrite(ctx, ref)
	if err != nil {
		return compactionProgress{}, false, err
	}
	defer release()
	loaded, err := r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref})
	if err != nil {
		return compactionProgress{}, false, err
	}
	activeSession := loaded.Session
	events := mainInvocationEvents(loaded.Events)
	var result compact.Result
	records := &compactionInvocations{}
	compactCtx := records.context(r.withCompactActivity(r.compactionRequestContext(ctx), activeSession, turnID, sink))
	err = r.traceOperation(compactCtx, r.lifecycleEvent(compactCtx, agent.LifecycleCompact, "", ""), func(callCtx context.Context) error {
		var compactErr error
		result, compactErr = compactFn(callCtx, activeSession, events, loaded.State)
		return errors.Join(compactErr, r.persistCompactionInvocations(callCtx, &activeSession, turnID, records))
	})
	if err != nil {
		r.publishCompactFailureNotice(activeSession, turnID, sink, err)
		return compactionProgress{}, false, err
	}
	if !result.Compacted || result.CompactEvent == nil {
		return compactionProgress{}, false, nil
	}
	if progress := compactionProgressFromEvent(result.CompactEvent); progress.hasCompactData && !progress.hasSourceProgress() {
		return compactionProgress{}, true, nil
	}
	persisted, err := r.persistCompactionArtifacts(ctx, &activeSession, loaded, turnID, result)
	if err != nil {
		r.publishCompactFailureNotice(activeSession, turnID, sink, err)
		return compactionProgress{}, false, err
	}
	r.publishCompactCompletion(sink, persisted)
	return compactionProgressFromEvent(persisted), true, nil
}

type compactionProgress struct {
	eventID             string
	hasCompactData      bool
	sourceEventCount    int
	summarizedThroughID string
}

func compactionProgressFromEvent(event *session.Event) compactionProgress {
	if event == nil {
		return compactionProgress{}
	}
	progress := compactionProgress{
		eventID: strings.TrimSpace(event.ID),
	}
	if data, ok := session.CheckpointDataFromEvent(event); ok {
		progress.hasCompactData = true
		progress.sourceEventCount = data.SourceEventCount
		progress.summarizedThroughID = strings.TrimSpace(data.SummarizedThroughID)
	}
	return progress
}

func (p compactionProgress) madeDurableProgress() bool {
	if strings.TrimSpace(p.eventID) == "" {
		return false
	}
	if !p.hasCompactData {
		return true
	}
	return p.hasSourceProgress()
}

func (p compactionProgress) hasSourceProgress() bool {
	return p.sourceEventCount > 0 || p.summarizedThroughID != ""
}

func (r *Runtime) publishCompactFailureNotice(activeSession session.Session, turnID string, sink *runner, cause error) {
	if sink == nil || cause == nil {
		return
	}
	notice := buildCompactFailureNoticeEvent(activeSession, turnID, r.now(), cause)
	sink.publishEvent(normalizeEvent(activeSession, turnID, notice))
}
