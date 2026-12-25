package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func (r *Runtime) prepareTurnInputs(ctx context.Context, active session.Session, turnID string, req agent.RunRequest) ([]*session.Event, error) {
	events, err := buildRunInputEvents(active, turnID, req)
	if err != nil {
		return nil, err
	}
	events, err = r.prepareHookInputs(ctx, events)
	if err != nil {
		return nil, err
	}
	start, err := r.runTurnStartHooks(ctx)
	if err != nil {
		return nil, err
	}
	return append(events, start...), nil
}

func buildRunInputEvents(
	activeSession session.Session,
	turnID string,
	req agent.RunRequest,
) ([]*session.Event, error) {
	inputs := communicationInputsFromRunRequest(req)
	if len(inputs) == 0 {
		return nil, nil
	}
	events := make([]*session.Event, 0, len(inputs))
	for index, item := range inputs {
		event, err := runtimeinput.NewEvent(normalizeInputKind(req.InputKind), item, nil)
		if err != nil {
			return nil, err
		}
		if event == nil {
			continue
		}
		scope := defaultScope(activeSession, turnID)
		event.Scope = &scope
		if id := strings.TrimSpace(req.InputOperationID); id != "" && normalizeInputKind(req.InputKind) == agent.SubmissionKindConversation && len(req.Inputs) == 0 {
			if event.Meta == nil {
				event.Meta = make(map[string]any)
			}
			event.Meta["input_operation_id"] = id
		}
		event.IdempotencyKey = "turn-input:" + strings.TrimSpace(turnID)
		if req.InputCompaction != nil {
			cloned := *req.InputCompaction
			cloned.UserEvidence = append([]string(nil), cloned.UserEvidence...)
			event.Compaction = &cloned
		}
		if len(inputs) > 1 {
			event.IdempotencyKey = fmt.Sprintf("turn-input:%s:%d", strings.TrimSpace(turnID), index)
		}
		events = append(events, event)
	}
	return events, nil
}

func communicationInputsFromRunRequest(req agent.RunRequest) []agent.AgentCommunicationInput {
	if len(req.Inputs) > 0 {
		return agent.CloneAgentCommunicationInputs(req.Inputs)
	}
	if strings.TrimSpace(req.Input) == "" && len(req.ContentParts) == 0 {
		return nil
	}
	return []agent.AgentCommunicationInput{{
		Source:       session.CloneActorRef(req.InputActor),
		Input:        req.Input,
		DisplayInput: req.DisplayInput,
		ContentParts: append([]model.ContentPart(nil), req.ContentParts...),
	}}
}

func normalizeInputKind(kind agent.SubmissionKind) agent.SubmissionKind {
	if kind == "" {
		return agent.SubmissionKindConversation
	}
	return kind
}

func buildSteeringInputEvents(active session.Session, turnID string, submission agent.Submission) ([]*session.Event, error) {
	if err := agent.ValidateSubmissionInputs(submission); err != nil {
		return nil, err
	}
	events, err := buildRunInputEvents(active, turnID, agent.RunRequest{
		InputKind: submission.Kind, Input: submission.Text,
		DisplayInput: session.ResolveDisplayInput(submission.DisplayInput, submission.Metadata),
		ContentParts: submission.ContentParts, InputActor: submission.Actor, Inputs: submission.Inputs,
	})
	for _, event := range events {
		// A steering admission is distinct from the initial turn-input identity.
		event.IdempotencyKey = ""
		preserveSteeringCorrelation(event, submission.Metadata)
	}
	return events, err
}

func (r *Runtime) commitSteering(ctx context.Context, active session.Session, turnID string, submission agent.Submission, reply *session.Event, source *requestmeta.Tracker, sink *runner) ([]model.Message, error) {
	events, err := buildSteeringInputEvents(active, turnID, submission)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	events, err = r.prepareHookInputs(ctx, events)
	if err != nil {
		return nil, err
	}
	if reply != nil {
		reply = normalizeEvent(active, turnID, reply)
		reply.ID = "assistant:" + reply.MessageID
		for i, event := range events {
			if event.ID == "" && event.IdempotencyKey == "" {
				event.IdempotencyKey = fmt.Sprintf("steering:%s:%d", reply.MessageID, i)
			}
		}
		events, err = r.appendConfirmedEventBatch(ctx, active.SessionRef, append([]*session.Event{reply}, events...))
	} else {
		events, err = r.appendInputEvents(ctx, active.SessionRef, events)
	}
	if err != nil {
		return nil, err
	}
	source.Append(events...)
	messages := make([]model.Message, 0, len(events))
	for _, event := range events {
		sink.publishEvent(event)
		// An interrupted reply is a client mirror, never provider history.
		if session.IsMirror(event) {
			continue
		}
		if message, ok := chat.InputMessage(ctx, event); ok {
			messages = append(messages, message)
		}
	}
	return messages, nil
}

// controllerInputParts projects the same effective messages passed to Session
// persistence into content supported by the ACP bridge.
func controllerInputParts(ctx context.Context, reader model.AttachmentReader, sessionID string, events []*session.Event) ([]model.ContentPart, error) {
	var parts []model.ContentPart
	for _, event := range events {
		if event.Message == nil {
			continue
		}
		for _, part := range event.Message.Parts {
			if media := part.Media; media != nil && media.Source.Kind == model.MediaSourceAttachment {
				data, err := model.LoadAttachment(ctx, reader, sessionID, media.Source.Attachment)
				if errors.Is(err, model.ErrAttachmentUnavailable) {
					parts = append(parts, model.ContentPart{Type: model.ContentPartText, Text: "[Image attachment unavailable]"})
					continue
				}
				if err != nil {
					return nil, err
				}
				parts = append(parts, model.ContentPart{Type: model.ContentPartImage, MimeType: media.MimeType, FileName: media.Name, Data: base64.StdEncoding.EncodeToString(data)})
				continue
			}
			if cp, ok := model.ContentPartFromPart(part); ok {
				parts = append(parts, cp)
			}
		}
	}
	return parts, nil
}

// preserveSteeringCorrelation carries Control's input receipt identity through
// the canonical append. Correlation is separate from the Session-owned message
// identity and the typed Actor/Scope; submission metadata cannot replace them.
func preserveSteeringCorrelation(event *session.Event, metadata map[string]any) {
	if event == nil {
		return
	}
	for _, key := range []string{"operation_id", "steering_operation_id"} {
		value, ok := metadata[key].(string)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		if event.Meta == nil {
			event.Meta = make(map[string]any, 2)
		}
		event.Meta[key] = value
	}
}

// appendInputEvents commits one admission before any of its events are published.
// A multi-message admission requires atomic storage; partial input is not a
// recoverable lifecycle record and must never fall back to individual appends.
func (r *Runtime) appendInputEvents(ctx context.Context, ref session.SessionRef, events []*session.Event) ([]*session.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	guard := session.RuntimeMutationGuard(ctx)
	var saved []*session.Event
	var err error
	if len(events) == 1 {
		var event *session.Event
		event, err = r.sessions.AppendEvent(ctx, session.AppendEventRequest{SessionRef: ref, MutationGuard: guard, Event: events[0]})
		if err == nil {
			return []*session.Event{event}, nil
		}
	} else {
		saved, err = r.sessions.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, MutationGuard: guard, Events: events})
	}
	if err == nil || ctx.Err() != nil || !session.IsCommitted(err) && !errorcode.Is(err, errorcode.Timeout) {
		return saved, err
	}
	// Reconcile the original durable input without re-entering the
	// submission pipeline or repeating any hook.
	return r.confirmEventBatch(ctx, ref, events, err)
}

// localInputContext keeps safe-point persistence and final admission closure
// with the producing Runtime, without exposing a Session writer to the Agent.
type localInputContext struct {
	agent.Context
	runtime       *Runtime
	runner        *runner
	contextSource func() (hook.ContextSource, error)
	contextEdit   func(string, string, hook.ContextEdit, func(context.Context) (func(), error)) ([]*session.Event, error)
	commit        func(agent.Submission, *session.Event) ([]model.Message, error)
}

func (c *localInputContext) DrainFinalSubmissions() ([]agent.Submission, error) {
	taskScopeFromContext(c.Context).stopCodeMode()
	if !taskScopeFromContext(c.Context).wait(c.Context, c.runner.inputReadySignal()) {
		return c.runner.drainSubmissions(), nil
	}
	if scope := asyncScope(c.Context); scope != nil {
		if err := scope.drainInFlight(c.runtime); err != nil {
			return nil, err
		}
	}
	return c.runner.drainFinalSubmissions(), nil
}

func (c *localInputContext) CommitSubmission(s agent.Submission, reply *session.Event) ([]model.Message, error) {
	return c.commit(s, reply)
}

func (c *localInputContext) ContextEditSource() (hook.ContextSource, error) {
	return c.contextSource()
}
func (c *localInputContext) CommitContextEdit(logical, name string, edit hook.ContextEdit, validate func(context.Context) (func(), error)) ([]*session.Event, error) {
	return c.contextEdit(logical, name, edit, validate)
}
