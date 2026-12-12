// Package appendtx adapts the reference stores' append operations to Session
// transaction preparation. Each Store supplies its own locked snapshot and
// commit primitive. Session owns validation, idempotency and revision checks.
package appendtx

import "github.com/caelis-labs/caelis/agent-sdk/session"

// Request keeps the mutation guard and target together with the proposed
// changes. The Store fills in the durable fields only after authorization.
type Request struct {
	Ref     session.SessionRef
	Guard   session.MutationGuard
	Changes session.PrepareAppendTransactionRequest
}

// Batch requests the ordinary event and optional state mutation.
func Batch(req session.AppendEventsAndUpdateStateRequest) Request {
	return Request{Ref: req.SessionRef, Guard: req.MutationGuard, Changes: session.PrepareAppendTransactionRequest{
		Events: req.Events, ExpectedRevision: req.ExpectedRevision,
		TransactionID: req.TransactionID, MutationDigest: req.MutationDigest, UpdateState: req.UpdateState,
	}}
}

// BatchResult hands the detached results to the caller. A successful state-only
// commit returns an empty slice, as distinct from a skipped or failed request.
func BatchResult(tx session.PreparedAppendTransaction, err error) ([]*session.Event, error) {
	if err != nil {
		return nil, err
	}
	if tx.Prepared.Events == nil {
		return []*session.Event{}, nil
	}
	return tx.Prepared.Events, nil
}

// BindController commits the handoff event, controller and derived state together.
func BindController(req session.BindControllerWithEventRequest) Request {
	return Request{Ref: req.SessionRef, Guard: req.MutationGuard, Changes: session.PrepareAppendTransactionRequest{
		Events: []*session.Event{req.Event}, ExpectedRevision: req.ExpectedRevision,
		TransactionID: req.TransactionID, MutationDigest: req.MutationDigest, UpdateState: req.UpdateState,
		MutateSession: func(active *session.Session, _ session.PreparedAppendEvents) (bool, error) {
			active.Controller = session.CloneControllerBinding(req.Binding)
			return true, nil
		},
	}}
}

// PutParticipant binds the participant at the checked delegation.
func PutParticipant(req session.PutParticipantWithEventRequest) Request {
	return Request{Ref: req.SessionRef, Guard: req.MutationGuard, Changes: session.PrepareAppendTransactionRequest{
		Events: []*session.Event{req.Event}, ExpectedRevision: req.ExpectedRevision,
		MutateSession: func(active *session.Session, _ session.PreparedAppendEvents) (bool, error) {
			return session.PutParticipantBindingWithDelegation(active, req.Binding, req.ExpectedDelegationID)
		},
	}}
}

// RemoveParticipant detaches only the requested delegation.
func RemoveParticipant(req session.RemoveParticipantWithEventRequest) Request {
	return Request{Ref: req.SessionRef, Guard: req.MutationGuard, Changes: session.PrepareAppendTransactionRequest{
		Events: []*session.Event{req.Event}, ExpectedRevision: req.ExpectedRevision,
		MutateSession: func(active *session.Session, _ session.PreparedAppendEvents) (bool, error) {
			return session.RemoveParticipantBindingWithDelegation(active, req.ParticipantID, req.ExpectedDelegationID)
		},
	}}
}

// ParticipantResult returns the exact committed binding and event even when
// the Store reported a post-commit failure. A failed preparation has neither.
func ParticipantResult(tx session.PreparedAppendTransaction, err error) (session.Session, *session.Event, error) {
	if len(tx.Prepared.Events) == 0 {
		return session.Session{}, nil, err
	}
	return session.CloneSession(tx.Session), tx.Prepared.Events[0], err
}
