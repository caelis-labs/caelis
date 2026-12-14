package runtime

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type participantInputReservation struct {
	ref    session.SessionRef
	keys   map[participantPromptKey]struct{}
	cancel context.CancelFunc
	done   chan struct{}
	// taskID identifies the child endpoint an admission may create or activate.
	taskID string
	// A successful asynchronous Spawn transfers context cleanup to its producer.
	retainProducerContext bool
}

// reserveParticipantInput creates a revocable admission while the caller owns
// this Session's participant queue and its validated bindings are still current.
func (r *Runtime) reserveParticipantInput(ctx context.Context, ref session.SessionRef, bindings []session.ParticipantBinding, taskID string) (context.Context, *participantInputReservation) {
	ctx, cancel := context.WithCancel(ctx)
	reservation := &participantInputReservation{ref: ref, taskID: taskID, keys: map[participantPromptKey]struct{}{}, cancel: cancel, done: make(chan struct{})}
	for _, binding := range bindings {
		if binding.ID != "" {
			reservation.keys[participantPromptKey{sessionID: ref.SessionID, participantID: binding.ID}] = struct{}{}
		}
	}
	r.participantMu.Lock()
	defer r.participantMu.Unlock()
	if r.participantInputPins == nil {
		r.participantInputPins = map[participantPromptKey]int{}
	}
	if r.participantInputs == nil {
		r.participantInputs = map[*participantInputReservation]struct{}{}
	}
	for key := range reservation.keys {
		r.participantInputPins[key]++
	}
	r.participantInputs[reservation] = struct{}{}
	return ctx, reservation
}

func (r *Runtime) releaseParticipantInputPinsLocked(reservation *participantInputReservation) {
	for key := range reservation.keys {
		r.participantInputPins[key]--
		if r.participantInputPins[key] == 0 {
			delete(r.participantInputPins, key)
		}
	}
	reservation.keys = nil
}

func (r *Runtime) finishParticipantInput(reservation *participantInputReservation) {
	r.participantMu.Lock()
	r.releaseParticipantInputPinsLocked(reservation)
	delete(r.participantInputs, reservation)
	r.participantMu.Unlock()
	if !reservation.retainProducerContext {
		reservation.cancel()
	}
	close(reservation.done)
}

// Pins outlive the queue ticket. The ticket release is idempotent, so the
// caller can defer it for validation failures and hand it off on success.
func (r *Runtime) awaitParticipantInput(ctx context.Context, ref session.SessionRef, releaseTopology func(), bindings []session.ParticipantBinding, taskID string, submit func(context.Context) error) error {
	ctx, reservation := r.reserveParticipantInput(ctx, ref, bindings, taskID)
	releaseTopology()
	defer r.finishParticipantInput(reservation)
	if err := ctx.Err(); err != nil {
		return err
	}
	return submit(ctx)
}

// participantInputMutationErrorLocked fences removal/replacement for the whole
// admission wait, including its uncertain outcome, without blocking topology.
func (r *Runtime) participantInputMutationErrorLocked(ref session.SessionRef, id string) error {
	r.participantMu.Lock()
	defer r.participantMu.Unlock()
	if r.participantInputPins[participantPromptKey{sessionID: ref.SessionID, participantID: id}] > 0 {
		return errorcode.New(errorcode.Conflict, "Participant has an input admission in progress")
	}
	return nil
}
