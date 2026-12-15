package gatewayapp

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/projection"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// The Kernel serializes callbacks for one Turn. The recorder consumes only
// committed result positions and producer terminal facts, independently of
// whether the Session feed can deliver to a client.
type sessionWorkbenchObserver struct {
	kernel.TurnEventObserver
	store       *appserver.SessionWorkbenchStore
	ref         session.SessionRef
	diagnostics *slog.Logger
	turn        appserver.SessionWorkbenchTurn
	turnID      string
	events      session.EventAppender
	lastResult  uint64
}

func (s *runtimeComposition) controlMainTurnObserver(ref session.SessionRef, operationID string) (kernel.TurnEventObserver, func()) {
	observer, release := s.controlTurnObserver(ref, operationID)
	if s.authorities.sessionWorkbench == nil {
		return observer, release
	}
	return &sessionWorkbenchObserver{
		TurnEventObserver: observer, events: s.sessions, store: s.authorities.sessionWorkbench, ref: ref, diagnostics: s.authorities.diagnostics,
	}, release
}

func (o *sessionWorkbenchObserver) ObserveTurnAdmission(ctx context.Context, turnID string) error {
	turn, err := o.store.BeginTurn(ctx, o.ref, turnID)
	if err != nil {
		return appserver.NewOutcomeError(appserver.OutcomeRejected,
			errorcode.Wrap(errorcode.Unavailable, "could not record Session Turn admission", err))
	}
	o.turn, o.turnID = turn, turnID
	return nil
}

func (o *sessionWorkbenchObserver) ObserveTurnResult(ctx context.Context, seq uint64) {
	if o.turnID == "" || seq <= o.lastResult {
		return
	}
	o.lastResult = seq
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := o.store.RecordResult(write, o.turn, seq); err != nil && o.diagnostics != nil {
		o.diagnostics.Warn("Session workbench could not record result", "session_id", o.ref.SessionID, "error", err)
	}
}

func (o *sessionWorkbenchObserver) ObserveTurnEvent(ctx context.Context, env eventstream.Envelope) error {
	if eventstream.IsTurnTerminalLifecycle(env) && env.Scope == eventstream.ScopeMain {
		seq := uint64(0)
		if o.turnID != "" && env.TurnID == o.turnID && env.SessionID == o.ref.SessionID {
			write, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			result, err := o.store.FinishTurn(write, o.turn, o.lastResult, env.Lifecycle.State)
			cancel()
			if env.Lifecycle.State == eventstream.LifecycleStateFailed {
				// A slow workbench index cannot consume the independent Session
				// replay budget or replace the producer's original terminal error.
				started := time.Now()
				mirror, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
				mirrorErr := o.mirrorFailure(mirror, &env)
				stop()
				if mirrorErr != nil && o.diagnostics != nil {
					o.diagnostics.Warn("Control Turn failure unavailable for replay", "session_id", o.ref.SessionID, "turn_id", o.turnID, "phase", "failure_replay", "elapsed_ms", time.Since(started).Milliseconds(), "code", (eventstream.Envelope{Err: mirrorErr}).FailureCode())
				}
			}
			seq = max(result, o.lastResult)
			if err != nil && o.diagnostics != nil {
				o.diagnostics.Warn("Session workbench could not record terminal outcome", "session_id", o.ref.SessionID, "error", err)
			}
		}
		eventstream.SetSessionResultSequence(&env, seq)
	}
	if o.TurnEventObserver != nil {
		return o.TurnEventObserver.ObserveTurnEvent(ctx, env)
	}
	return nil
}

// The Kernel still owns this main Turn's slot. Bind the mirror to the
// committed head and its revision so a late failure cannot replace a newer
// Turn. A denied or uncertain write leaves the live terminal intact.
func (o *sessionWorkbenchObserver) mirrorFailure(ctx context.Context, env *eventstream.Envelope) error {
	reader, ok := o.events.(session.EventCheckpointReader)
	if !ok {
		return errors.New("Session checkpoint unavailable")
	}
	cut, err := reader.EventCheckpoint(ctx, o.ref)
	if err != nil {
		return err
	}
	head := cut.LastClientReplayEvent
	if head == nil || head.Scope == nil || head.Scope.TurnID != o.turnID || head.Scope.Participant.ID != "" || head.ChildOrigin != nil ||
		head.Lifecycle != nil && eventstream.IsTerminalLifecycleState(head.Lifecycle.Status) {
		return errors.New("unconfirmed Session Turn head")
	}
	key := "turn-failure:" + o.turnID
	stored, err := o.events.AppendEvent(ctx, session.AppendEventRequest{
		SessionRef: o.ref, ExpectedRevision: &cut.Session.Revision,
		MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeLifecycle),
		Event: &session.Event{
			Type: session.EventTypeLifecycle, Visibility: session.VisibilityMirror, Time: env.OccurredAt, IdempotencyKey: key,
			Scope: &session.EventScope{TurnID: o.turnID}, Lifecycle: &session.EventLifecycle{Status: eventstream.LifecycleStateFailed},
		},
	})
	if err != nil {
		if !session.IsCommitted(err) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// The file Store can lose its response after committing the WAL. A
		// later head cannot authorize a second mirror or position this failure.
		read, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		confirmed, readErr := reader.EventCheckpoint(read, o.ref)
		stored = confirmed.LastClientReplayEvent
		if readErr != nil || stored == nil || stored.Seq <= head.Seq || !session.IsMirror(stored) || stored.IdempotencyKey != key || stored.Lifecycle == nil || stored.Lifecycle.Status != eventstream.LifecycleStateFailed {
			return errors.Join(err, readErr)
		}
	}
	// Use the same position for live publication and replay. Keep live
	// execution targets and error details out of durable history.
	base := projection.EnvelopeBaseFromSessionEvent(o.ref, stored, projection.SessionEventTransport{})
	events := projection.ProjectSessionEventEnvelope(base, stored)
	if len(events) != 1 || events[0].Position == nil || events[0].Position.Durable == nil || !eventstream.IsTurnTerminalLifecycle(events[0]) || events[0].TurnID != o.turnID {
		return errors.New("unpositioned Session Turn terminal")
	}
	e := events[0]
	env.EventID, env.ProjectionID, env.Position, env.Delivery = e.EventID, e.ProjectionID, e.Position, e.Delivery
	return nil
}
