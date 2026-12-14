package runtime

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// A failed write may already have committed. Read back the original ID/key and
// compare through the Store's full-payload idempotency contract. Absence is not
// permission to replay with a new identity. This function never writes.
func (r *Runtime) reconcileEventAppend(ctx context.Context, ref session.SessionRef, want *session.Event) (*session.Event, error) {
	cleanup, cancel := toolbinding.ResultSettlementContext(ctx)
	defer cancel()
	confirmed, _, err := r.readEventAppend(cleanup, ref, want)
	return confirmed, err
}

func (r *Runtime) readEventAppend(ctx context.Context, ref session.SessionRef, want *session.Event) (*session.Event, uint64, error) {
	if want == nil || session.IsTransient(want) || (want.ID == "" && want.IdempotencyKey == "") {
		return nil, 0, session.ErrInvalidEvent
	}
	rev, batch, err := r.checkAppend(ctx, ref, []*session.Event{want})
	if err != nil || len(batch.Persisted) != 0 || len(batch.Events) != 1 {
		return nil, rev, err
	}
	return batch.Events[0], rev, nil
}

// appendToolRecord persists a nested call before dispatch or a result
// after execution. A lost acknowledgement never invokes the tool or its
// hooks. The recovery budget covers one read, guarded write and readback.
func (r *Runtime) appendToolRecord(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	if req.Event.Type == session.EventTypeToolCall && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	write, cancel := toolbinding.ResultSettlementContext(ctx)
	saved, cause := r.sessions.AppendEvent(write, req)
	cancel()
	if cause == nil {
		return saved, nil
	}

	recovery, cancel := toolbinding.ResultSettlementContext(ctx)
	defer cancel()
	event := req.Event
	confirmed, revision, err := r.readEventAppend(recovery, req.SessionRef, event)
	if confirmed != nil {
		return confirmed, nil
	}
	if err != nil || session.IsCommitted(cause) || !errorcode.Is(cause, errorcode.Timeout) ||
		event.ID == "" || event.IdempotencyKey == "" || event.Tool == nil || event.Tool.Execution.ItemID == "" ||
		ctx.Err() != nil {
		return nil, errors.Join(cause, err)
	}
	// A confirmed receipt needs only its indexed row. Only an absent
	// occurrence needs history to prove the live Host still owns it.
	loaded, err := r.sessions.LoadSession(recovery, session.LoadSessionRequest{SessionRef: req.SessionRef, IncludeTransient: true})
	if err != nil {
		return nil, errors.Join(cause, err)
	}
	if loaded.Session.Revision != revision {
		confirmed, _, readErr := r.readEventAppend(recovery, req.SessionRef, event)
		if confirmed != nil {
			return confirmed, nil
		}
		return nil, errors.Join(cause, readErr)
	}
	ok, err := canRepairToolRecord(ctx, event, loaded.Events)
	if err != nil || !ok || ctx.Err() != nil || recovery.Err() != nil {
		return nil, errors.Join(cause, err)
	}
	req.ExpectedRevision = &loaded.Session.Revision
	deadline, _ := recovery.Deadline()
	repair, stop := context.WithDeadline(ctx, deadline)
	saved, err = r.sessions.AppendEvent(repair, req)
	stop()
	if err == nil {
		return saved, nil
	}
	confirmed, _, readErr := r.readEventAppend(recovery, req.SessionRef, event)
	if confirmed != nil {
		return confirmed, nil
	}
	return nil, errors.Join(err, readErr)
}

func canRepairToolRecord(ctx context.Context, event *session.Event, history []*session.Event) (bool, error) {
	fact := event.Tool
	if event.Type == session.EventTypeToolCall {
		// Only this Host owns an unexecuted child occurrence. Recheck
		// discovery at the cut used for CAS. Policy, target validation and
		// the live Host gate still run at the normal dispatch boundary.
		call := tool.Call{ID: fact.ID, Name: fact.Name}
		host, err := codeModeAdmissionFor(ctx, call)
		if err != nil || host == nil || fact.Execution != tool.InvocationFromContext(ctx) {
			return false, err
		}
		var index session.DispatchIndex
		for _, e := range history {
			if e != nil && e.Tool != nil && e.Tool.Execution == fact.Execution {
				return false, nil
			}
			index.Append(e)
		}
		err = validateRecordedCodeModeBinding(ctx, index.DispatchHistory, call)
		return err == nil, err
	}
	// A repair under a different ID may have settled the same occurrence.
	// Only rewrite a successful result for an exact, still pending call.
	if event.Type != session.EventTypeToolResult || fact.Outcome != session.ToolOutcomeSucceeded {
		return false, nil
	}
	pairs, err := session.PairToolFacts(history)
	if err != nil {
		return false, err
	}
	for _, pair := range pairs {
		call := pair.Call.Tool
		if call.Execution == fact.Execution {
			return call.ID == fact.ID && call.Name == fact.Name && pair.Result == nil, nil
		}
	}
	return false, nil
}

func (r *Runtime) appendConfirmedEventBatch(ctx context.Context, ref session.SessionRef, events []*session.Event) ([]*session.Event, error) {
	persisted, err := r.sessions.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, MutationGuard: session.RuntimeMutationGuard(ctx), Events: events})
	if err == nil {
		return persisted, nil
	}
	return r.confirmEventBatch(ctx, ref, events, err)
}

// Confirm the entire batch at a single durable revision. A timed-out
// initial prompt is also repairable if the Session owner proves absence.
// Steering, hooks and tool batches never take this repair path.
func (r *Runtime) confirmEventBatch(ctx context.Context, ref session.SessionRef, events []*session.Event, cause error) ([]*session.Event, error) {
	for _, e := range events {
		if e == nil || session.IsTransient(e) || e.ID == "" && e.IdempotencyKey == "" {
			return nil, cause
		}
	}
	read, cancel := toolbinding.ResultSettlementContext(ctx)
	defer cancel()
	rev, batch, err := r.checkAppend(read, ref, events)
	if err != nil || len(batch.Events) != len(events) {
		return nil, errors.Join(cause, err)
	}
	if len(batch.Persisted) == 0 {
		return batch.Events, nil
	}
	if len(events) != 1 || ctx.Err() != nil || read.Err() != nil || session.IsCommitted(cause) || !errorcode.Is(cause, errorcode.Timeout) {
		return nil, cause
	}
	input := events[0]
	guard := session.RuntimeMutationGuard(ctx)
	if input.Type != session.EventTypeUser || input.Scope == nil || input.Scope.TurnID == "" || input.IdempotencyKey != "turn-input:"+input.Scope.TurnID || guard.Authority != session.MutationAuthorityRuntime || guard.FenceID == "" {
		return nil, cause
	}
	deadline, _ := read.Deadline()
	repair, stop := context.WithDeadline(ctx, deadline)
	saved, err := r.sessions.AppendEvent(repair, session.AppendEventRequest{SessionRef: ref, Event: input, MutationGuard: guard, ExpectedRevision: &rev})
	stop()
	if err == nil {
		return []*session.Event{saved}, nil
	}
	_, batch, readErr := r.checkAppend(read, ref, events)
	if readErr == nil && len(batch.Persisted) == 0 && len(batch.Events) == 1 {
		return batch.Events, nil
	}
	return nil, errors.Join(err, readErr)
}

func (r *Runtime) checkAppend(ctx context.Context, ref session.SessionRef, events []*session.Event) (uint64, session.PreparedAppendEvents, error) {
	var revision uint64
	var existing []*session.Event
	var err error
	if reader, ok := r.sessions.(session.AppendMatchReader); ok {
		revision, existing, err = reader.AppendMatches(ctx, ref, events)
	} else {
		var loaded session.LoadedSession
		loaded, err = r.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref, IncludeTransient: true})
		revision, existing = loaded.Session.Revision, loaded.Events
	}
	if err != nil {
		return 0, session.PreparedAppendEvents{}, err
	}
	prepared, err := session.PrepareEventsForAppend(session.PrepareEventsForAppendRequest{SessionID: ref.SessionID, Events: events, ExistingEvents: existing, Now: r.now()})
	return revision, prepared, err
}
