package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel/hooks"
	"github.com/google/uuid"
)

func (g *Gateway) BeginTurn(ctx context.Context, req BeginTurnRequest) (BeginTurnResult, error) {
	ref, err := g.turnStartTarget(ctx, req.SessionRef, "")
	if err != nil {
		return BeginTurnResult{}, err
	}
	activeSession, err := g.sessions.Session(ctx, ref)
	if err != nil {
		return BeginTurnResult{}, wrapSessionError(err)
	}
	req.SessionRef = activeSession.SessionRef
	if err := g.recoverLostActiveRun(ctx, activeSession.SessionRef); err != nil {
		return BeginTurnResult{}, err
	}
	runtimeParent := ctx
	if req.RuntimeContext != nil {
		runtimeParent = req.RuntimeContext
	}
	runCtx, cancel := context.WithCancel(runtimeParent)
	cancelFn := sync.OnceValue(func() bool {
		cancel()
		return true
	})
	approvals := g.sessionApprovals(activeSession.SessionRef)
	g.mu.Lock()
	if g.quiescing {
		g.mu.Unlock()
		cancel()
		return BeginTurnResult{}, hostClosingError()
	}
	if g.sessionTurnAdmissionBlockedLocked(activeSession.SessionID) {
		g.mu.Unlock()
		cancel()
		return BeginTurnResult{}, turnAdmissionBlockedError()
	}
	if _, ok := g.active[activeSession.SessionID]; ok {
		g.mu.Unlock()
		cancel()
		return BeginTurnResult{}, activeRunConflictError()
	}
	handleID := g.allocateID("handle")
	runID := g.allocateID("run")
	turnID := "turn-" + uuid.NewString()
	handle := newTurnHandle(turnHandleConfig{
		ctx:                     runCtx,
		handleID:                handleID,
		runID:                   runID,
		turnID:                  turnID,
		activeKind:              ActiveTurnKindKernel,
		sessionRef:              activeSession.SessionRef,
		createdAt:               g.clock(),
		allowPendingSubmissions: true,
		waitForRunnerSubmission: true,
		prepareSubmission: func(submitCtx context.Context, submitReq SubmitRequest) (SubmitRequest, error) {
			return g.prepareSubmitRequest(submitCtx, activeSession, submitReq)
		},
		cancel: func() bool {
			return cancelFn()
		},
		approvals:                 approvals,
		observer:                  req.Observer,
		projectApproval:           g.approvalProjector(activeSession.SessionRef, turnID),
		projectApprovalSettlement: g.approvalSettlementProjector(activeSession.SessionRef, turnID),
	})
	g.active[activeSession.SessionID] = handle
	g.signalActiveChangedLocked()
	g.mu.Unlock()

	// Dispatch SessionStart hooks before resolving the first model invocation.
	// Hook outputs are persisted as plugin context hints, not provider system messages.
	if err := g.dispatchSessionStartHooks(ctx, activeSession, handle); err != nil {
		cancelFn()
		handle.finish()
		g.releaseActive(activeSession.SessionID, handle)
		return BeginTurnResult{}, fmt.Errorf("gateway: failed to dispatch SessionStart hooks: %w", err)
	}

	req, err = g.prepareBeginTurnRequest(ctx, activeSession, req)
	if err != nil {
		cancelFn()
		handle.finish()
		g.releaseActive(activeSession.SessionID, handle)
		return BeginTurnResult{}, err
	}
	resolved, err := g.resolveBeginTurn(ctx, activeSession, req)
	if err != nil {
		cancelFn()
		handle.finish()
		g.releaseActive(activeSession.SessionID, handle)
		return BeginTurnResult{}, err
	}
	resolved.RunRequest.Request = resolved.RunRequest.Request.WithDefaults(g.requestOptions(req))
	// ACP-controlled sessions execute through the external controller backend;
	// local model/tool/sandbox requirements do not describe that invocation.
	if g.executionValidator != nil && activeSession.Controller.Kind != session.ControllerKindACP {
		if err := g.executionValidator.ValidateExecutionRequest(resolved.RunRequest); err != nil {
			cancelFn()
			handle.finish()
			g.releaseActive(activeSession.SessionID, handle)
			return BeginTurnResult{}, err
		}
	}
	if err := handle.observeTurnAdmission(ctx); err != nil {
		cancelFn()
		handle.finish()
		g.releaseActive(activeSession.SessionID, handle)
		return BeginTurnResult{}, err
	}
	g.mu.Lock()
	if g.active[activeSession.SessionID] == handle {
		g.noteActiveHandleLocked(activeSession.SessionID, handle)
	}
	g.mu.Unlock()

	handle.publishStarted()
	go g.runTurn(runCtx, runtimeParent, cancelFn, activeSession, req, resolved, handle)

	return BeginTurnResult{
		Session: activeSession,
		Handle:  handle,
	}, nil
}

func (h *turnHandle) observeTurnAdmission(ctx context.Context) error {
	observer, ok := h.observer.(TurnAdmissionObserver)
	if !ok {
		return nil
	}
	h.observerMu.Lock()
	defer h.observerMu.Unlock()
	return observer.ObserveTurnAdmission(ctx, h.TurnID())
}

func (g *Gateway) resolveBeginTurn(ctx context.Context, activeSession session.Session, req BeginTurnRequest) (ResolvedTurn, error) {
	if activeSession.Controller.Kind == session.ControllerKindACP {
		if resolver, ok := g.resolver.(ControllerTurnResolver); ok && resolver != nil {
			return resolver.ResolveControllerTurn(ctx, req)
		}
		return ResolvedTurn{
			RunRequest: agent.RunRequest{
				SessionRef:   activeSession.SessionRef,
				InputKind:    req.InputKind,
				Input:        req.Input,
				DisplayInput: strings.TrimSpace(req.DisplayInput),
				ContentParts: append([]model.ContentPart(nil), req.ContentParts...),
				Inputs:       agent.CloneAgentCommunicationInputs(req.Inputs),
				InputActor:   session.CloneActorRef(req.InputActor),
			},
		}, nil
	}
	return g.resolver.ResolveTurn(ctx, req)
}

func (g *Gateway) requestOptions(req BeginTurnRequest) agent.ModelRequestOptions {
	if g == nil || g.request == nil {
		return req.Request
	}
	return req.Request.WithDefaults(g.request.ResolveTurnRequest(req))
}

func (g *Gateway) allocateID(prefix string) string {
	id := g.nextID.Add(1)
	return fmt.Sprintf("%s-%d", prefix, id)
}

func (g *Gateway) runTurn(
	ctx context.Context,
	runtimeParent context.Context,
	cancel func() bool,
	session session.Session,
	req BeginTurnRequest,
	resolved ResolvedTurn,
	handle *turnHandle,
) {
	defer handle.finishRuntime(runtimeParent, func() {
		g.releaseActive(session.SessionID, handle)
	})
	defer cancel()

	runReq := resolved.RunRequest
	runReq.SessionRef = session.SessionRef
	runReq.TurnID = handle.TurnID()
	if req.InputKind == SubmissionKindConversation {
		runReq.InputOperationID, _ = req.Metadata["operation_id"].(string)
	}
	runReq.ControllerTargetSessionID = req.ControllerTargetSessionID
	if runReq.InputKind == "" {
		runReq.InputKind = req.InputKind
	}
	if strings.TrimSpace(runReq.Input) == "" {
		runReq.Input = req.Input
	}
	if strings.TrimSpace(runReq.DisplayInput) == "" {
		runReq.DisplayInput = strings.TrimSpace(req.DisplayInput)
	}
	if len(runReq.ContentParts) == 0 && len(req.ContentParts) > 0 {
		runReq.ContentParts = append([]model.ContentPart(nil), req.ContentParts...)
	}
	if runReq.InputActor.Kind == "" && strings.TrimSpace(runReq.InputActor.ID) == "" && strings.TrimSpace(runReq.InputActor.Name) == "" {
		runReq.InputActor = req.InputActor
	}
	if len(runReq.Inputs) == 0 && len(req.Inputs) > 0 {
		runReq.Inputs = agent.CloneAgentCommunicationInputs(req.Inputs)
	}
	normalizeRunRequestPolicyProfile(&runReq)
	runReq.ApprovalRequester = approvalRequesterFunc(func(approvalCtx context.Context, req approval.Request) (approval.Response, error) {
		reviewModel := runReq.AgentSpec.Model
		if req.ProducingModel != nil {
			// A later model request can select a different model during this
			// Turn. Approval keeps the model pinned to the producing tool call.
			reviewModel = req.ProducingModel
		}
		return g.resolveApprovalRequest(ctx, approvalCtx, handle, &req, reviewModel)
	})
	runReq.SourceObserver = agent.SourceEventObserverFunc(func(observeCtx context.Context, event agent.SourceEvent) error {
		return g.observeSourceEvent(observeCtx, session, handle, event)
	})

	result, err := g.runtime.Run(ctx, runReq)
	if err != nil {
		handle.publishError(err)
		return
	}
	if result.Handle == nil {
		return
	}
	handle.setRunner(result.Handle)
	defer result.Handle.Close()
	// Cancellation stops the producer through both runCtx and Runner.Cancel, but
	// it must not also short-circuit the drain. Releasing the active Turn before
	// the Runner has finished can expose an execution fence that the supposedly
	// completed Turn still owns to the next control mutation.
	if err := result.Handle.WaitCompletion(context.WithoutCancel(ctx)); err != nil && !handle.didFail() {
		handle.publishError(err)
	}
}

func normalizeRunRequestPolicyProfile(req *agent.RunRequest) {
	if req == nil || len(req.AgentSpec.Metadata) == 0 {
		return
	}
	if raw, ok := req.AgentSpec.Metadata[policyapi.MetadataPolicyProfile].(string); ok {
		profile := policyapi.NormalizeProfileName(raw)
		if profile == "" {
			delete(req.AgentSpec.Metadata, policyapi.MetadataPolicyProfile)
			return
		}
		req.AgentSpec.Metadata[policyapi.MetadataPolicyProfile] = profile
		return
	}
	delete(req.AgentSpec.Metadata, policyapi.MetadataLegacyPolicyMode)
}

func (g *Gateway) runParticipantTurn(
	ctx context.Context,
	runtimeParent context.Context,
	cancel func() bool,
	session session.Session,
	req PromptParticipantRequest,
	handle *turnHandle,
) {
	defer handle.finishRuntime(runtimeParent, func() {
		g.releaseActive(session.SessionID, handle)
	})
	defer cancel()

	runReq := agent.PromptParticipantRequest{
		SessionRef:     session.SessionRef,
		ParticipantID:  strings.TrimSpace(req.ParticipantID),
		TurnID:         strings.TrimSpace(handle.TurnID()),
		Input:          strings.TrimSpace(req.Input),
		DisplayInput:   strings.TrimSpace(req.DisplayInput),
		DisplayAddress: strings.TrimSpace(req.DisplayAddress),
		DisplayTitle:   strings.TrimSpace(req.DisplayTitle),
		ContentParts:   append([]model.ContentPart(nil), req.ContentParts...),
		Source:         strings.TrimSpace(req.Source),
		Stream:         true,
	}
	runReq.ApprovalRequester = approvalRequesterFunc(func(approvalCtx context.Context, req approval.Request) (approval.Response, error) {
		return g.resolveApprovalRequest(ctx, approvalCtx, handle, &req, nil)
	})
	runReq.SourceObserver = agent.SourceEventObserverFunc(func(observeCtx context.Context, event agent.SourceEvent) error {
		return g.observeSourceEvent(observeCtx, session, handle, event)
	})

	result, err := g.control.PromptParticipant(ctx, runReq)
	if err != nil {
		handle.publishError(err)
		return
	}
	if result.Handle == nil {
		return
	}
	handle.setRunner(result.Handle)
	defer result.Handle.Close()
	if err := result.Handle.WaitCompletion(context.WithoutCancel(ctx)); err != nil && !handle.didFail() {
		handle.publishError(err)
	}
}

func (g *Gateway) dispatchSessionStartHooks(ctx context.Context, sessionObj session.Session, handle *turnHandle) error {
	if len(g.sessionStartHooks) == 0 {
		return nil
	}

	for _, hook := range g.sessionStartHooks {
		// Calculate the digest of the full hook configuration
		hookBytes, err := json.Marshal(hook)
		if err != nil {
			return fmt.Errorf("plugin hooks: failed to marshal HookSpec: %w", err)
		}
		hasher := sha256.New()
		hasher.Write(hookBytes)
		digest := hex.EncodeToString(hasher.Sum(nil))

		stateKey := fmt.Sprintf("plugin.hooks.session_start.v1.%s.%s", hook.PluginID, digest)

		// Check if it has already been executed in this session
		state, err := g.sessions.SnapshotState(ctx, sessionObj.SessionRef)
		if err != nil {
			return fmt.Errorf("plugin hooks: failed to snapshot session state: %w", err)
		}
		if val, ok := state[stateKey].(bool); ok && val {
			continue
		}

		// Fallback check: scan session events to ensure exactly-once even if state update failed.
		// A hook has successfully run and persisted its output if we find a corresponding plugin context event.
		events, err := g.sessions.Events(ctx, session.EventsRequest{
			SessionRef:       sessionObj.SessionRef,
			IncludeTransient: true,
		})
		if err != nil {
			return fmt.Errorf("plugin hooks: failed to list session events: %w", err)
		}
		alreadyRun := false
		for _, ev := range events {
			meta := ev.Meta
			if meta["plugin_id"] == hook.PluginID && meta["event"] == "SessionStart" && meta["digest"] == digest && meta["source"] == "plugin_hook" {
				alreadyRun = true
				break
			}
		}
		if alreadyRun {
			// Best-effort backfill session state key to avoid event scans on subsequent turns
			_ = g.updateSessionState(ctx, sessionObj.SessionRef, session.RuntimeMutationGuard(ctx), func(state map[string]any) (map[string]any, error) {
				if state == nil {
					state = make(map[string]any)
				}
				state[stateKey] = true
				return state, nil
			})
			continue
		}

		// Run the hook
		res := hooks.Run(ctx, hook, sessionObj.SessionRef, sessionObj.CWD)

		if res.Error != nil || res.ExitCode != 0 {
			errMsg := ""
			if res.Error != nil {
				errMsg = res.Error.Error()
			}
			stderrSummary := strings.TrimSpace(res.Stderr)
			if len(stderrSummary) > 200 {
				stderrSummary = stderrSummary[:200] + "..."
			}
			lifecycleEvent := &session.Event{
				Type:       session.EventTypeLifecycle,
				Visibility: session.VisibilityCanonical,
				Meta: map[string]any{
					"plugin_id": hook.PluginID,
					"event":     "SessionStart",
					"digest":    digest,
					"source":    "plugin_hook",
				},
				Lifecycle: &session.EventLifecycle{
					Status: "failed",
					Reason: fmt.Sprintf("SessionStart hook for plugin %q failed", hook.PluginID),
					Meta: map[string]any{
						"plugin_id": hook.PluginID,
						"event":     "SessionStart",
						"exit_code": res.ExitCode,
						"error":     errMsg,
						"stderr":    stderrSummary,
					},
				},
			}
			if appendedEvent, appendErr := g.sessions.AppendEvent(ctx, session.AppendEventRequest{
				SessionRef: sessionObj.SessionRef,
				Event:      lifecycleEvent,
			}); appendErr == nil {
				handle.publishSessionEvent(appendedEvent)
				g.noteSessionCursor(sessionObj.SessionID, appendedEvent.ID)
			}

			if err := g.markSessionStartHookExecuted(ctx, sessionObj.SessionRef, stateKey); err != nil {
				return fmt.Errorf("plugin hooks: failed to update session state: %w", err)
			}
			continue
		}

		stdoutTrimmed := strings.TrimSpace(res.Stdout)
		vis := session.VisibilityCanonical
		eventType := session.EventTypeContext
		text := ""
		if stdoutTrimmed == "" {
			vis = session.VisibilityMirror
			eventType = session.EventTypeCustom
		} else {
			text = fmt.Sprintf("[Plugin context: %s]\n%s", hook.PluginID, stdoutTrimmed)
			if res.StdoutTruncated {
				text += "\n[Plugin context output truncated]"
			}
		}
		message := model.NewTextMessage(model.RoleUser, text)
		pluginContextEvent := &session.Event{
			Type:       eventType,
			Visibility: vis,
			Message:    &message,
			Text:       text,
			Actor:      session.ActorRef{Kind: session.ActorKindSystem, Name: "plugin"},
			Meta: map[string]any{
				"plugin_id":              hook.PluginID,
				"event":                  "SessionStart",
				"digest":                 digest,
				"source":                 "plugin_hook",
				"model_context_role":     string(model.RoleUser),
				"hidden_from_transcript": true,
				"truncated":              res.StdoutTruncated,
			},
		}
		appendedEvent, err := g.sessions.AppendEvent(ctx, session.AppendEventRequest{
			SessionRef: sessionObj.SessionRef,
			Event:      pluginContextEvent,
		})
		if err != nil {
			return fmt.Errorf("plugin hooks: failed to append plugin context event: %w", err)
		}
		handle.publishSessionEvent(appendedEvent)
		g.noteSessionCursor(sessionObj.SessionID, appendedEvent.ID)

		if err := g.markSessionStartHookExecuted(ctx, sessionObj.SessionRef, stateKey); err != nil {
			return fmt.Errorf("plugin hooks: failed to update session state: %w", err)
		}
	}

	return nil
}

func (g *Gateway) markSessionStartHookExecuted(ctx context.Context, ref session.SessionRef, stateKey string) error {
	return g.updateSessionState(ctx, ref, session.RuntimeMutationGuard(ctx), func(state map[string]any) (map[string]any, error) {
		if state == nil {
			state = make(map[string]any)
		}
		state[stateKey] = true
		return state, nil
	})
}
