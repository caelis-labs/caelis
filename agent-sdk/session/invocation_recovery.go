package session

import (
	"context"
	"errors"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// ReconcileInvocationReceipt resolves a failed append of a completed model
// attempt. It can settle only the original accounting record, never rerun a
// producer. A cancelled caller may confirm a commit but cannot start a repair.
func ReconcileInvocationReceipt(ctx context.Context, store Service, req AppendEventRequest, cause error) (*Event, error) {
	if cause == nil || !IsModelInvocationReceipt(req.Event) {
		return nil, errors.Join(cause, ErrInvalidEvent)
	}
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	found, err := readInvocationReceipt(recovery, store, req)
	if found != nil {
		return found, nil
	}
	if err != nil || IsCommitted(cause) || !errorcode.Is(cause, errorcode.Timeout) || ctx.Err() != nil {
		return nil, errors.Join(cause, err)
	}
	// Retain the original mutation claim. Concurrent changes, including a
	// late receipt under the same ID or key, are checked by the Store.
	if req.ExpectedRevision == nil {
		active, err := store.Session(recovery, req.SessionRef)
		if err != nil {
			return nil, errors.Join(cause, err)
		}
		req.ExpectedRevision = &active.Revision
	}
	if ctx.Err() != nil || recovery.Err() != nil {
		return nil, cause
	}
	deadline, _ := recovery.Deadline()
	repair, stop := context.WithDeadline(ctx, deadline)
	saved, err := store.AppendEvent(repair, req)
	stop()
	if err == nil {
		return saved, nil
	}
	found, readErr := readInvocationReceipt(recovery, store, req)
	if found != nil {
		return found, nil
	}
	return nil, errors.Join(err, readErr)
}

func readInvocationReceipt(ctx context.Context, store Service, req AppendEventRequest) (*Event, error) {
	var event *Event
	if reader, ok := store.(EventReceiptReader); ok {
		found, err := reader.EventReceipt(ctx, req.SessionRef, req.Event.ID)
		if err != nil {
			return nil, err
		}
		event = found
	} else {
		events, err := store.Events(ctx, EventsRequest{SessionRef: req.SessionRef, IncludeTransient: true})
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			if e != nil && (e.ID == req.Event.ID || e.IdempotencyKey == req.Event.IdempotencyKey) {
				event = e
				break
			}
		}
	}
	if event == nil {
		return nil, nil
	}
	prepared, err := PrepareEventsForAppend(PrepareEventsForAppendRequest{
		SessionID: req.SessionRef.SessionID, Events: []*Event{req.Event}, ExistingEvents: []*Event{event},
	})
	if err != nil {
		return nil, err
	}
	if event.ID != req.Event.ID || event.SessionID != req.SessionRef.SessionID || len(prepared.Persisted) != 0 || len(prepared.Events) != 1 {
		return nil, ErrInvalidEvent
	}
	return prepared.Events[0], nil
}
