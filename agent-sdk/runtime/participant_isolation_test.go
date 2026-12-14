package runtime

import (
	"context"
	"errors"
	"testing"

	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type stalledParticipantSession struct {
	session.Service
	started, release chan struct{}
	marker           error
}

func (s *stalledParticipantSession) Session(ctx context.Context, ref session.SessionRef) (session.Session, error) {
	if ref.SessionID == "slow" {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return session.Session{}, ctx.Err()
		}
	}
	return session.Session{}, s.marker
}

func TestParticipantReadStallIsSessionLocal(t *testing.T) {

	service := &stalledParticipantSession{started: make(chan struct{}), release: make(chan struct{}), marker: errors.New("reached Session store")}
	r := &Runtime{sessions: service}
	defer close(service.release)
	submit := func(ctx context.Context, id string) <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- r.SubmitParticipantInput(ctx, session.SessionRef{SessionID: id}, session.ParticipantBinding{ID: "source", SessionID: "child", DelegationID: "task"}, agent.AgentInput{Target: agent.AgentInputParent, Input: "message"}, nil)
		}()
		return done
	}
	submit(t.Context(), "slow")
	<-service.started
	peer := submit(t.Context(), "healthy")
	select {
	case err := <-peer:
		if !errors.Is(err, service.marker) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("peer could not read its own Session")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ref := session.SessionRef{SessionID: "slow"}
	first := sessionWriteTailForTest(&r.participantOrder, ref)
	same := submit(ctx, "slow")
	waitForSessionWriteTailChange(t, &r.participantOrder, ref, first)
	cancel()
	select {
	case err := <-same:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued same-Session cancellation = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("same Session cancellation queued behind stalled read")
	}
}
