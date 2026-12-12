package storetx

import (
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// IdleUpdate runs under the Store lock on a private copy of idle state.
type IdleUpdate func(*session.IdleCompactionState, session.SessionFence, session.LoadedSession) (IdleMutation, error)

// IdleMutation describes what must commit atomically with the updated state.
type IdleMutation struct {
	Event        *session.Event
	ReleaseFence bool
	BeforeCommit func() error
}

// IdleCheckpoint returns a committed checkpoint by identity or consumes
// its grant in the same transaction as the new checkpoint.
func IdleCheckpoint(req session.AppendIdleCompactionCheckpointRequest, now func() time.Time) IdleUpdate {
	return func(state *session.IdleCompactionState, active session.SessionFence, loaded session.LoadedSession) (IdleMutation, error) {
		replay, err := session.IdleCheckpointReplay(loaded, req.Event, now())
		if err != nil || replay != nil {
			return IdleMutation{Event: replay}, err
		}
		if err := state.ValidateAppend(req, active, loaded, now()); err != nil {
			return IdleMutation{}, err
		}
		// The grant may expire while preparing the WAL. Recheck the original
		// unconsumed authority just before the Store commits the new state.
		authority := session.CloneIdleCompactionState(*state)
		state.Window.Consumed = true
		return IdleMutation{
			Event: req.Event,
			BeforeCommit: func() error {
				return authority.ValidateAppend(req, active, loaded, now())
			},
		}, nil
	}
}
