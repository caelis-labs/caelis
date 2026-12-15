package gatewayapp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/kernel"
)

type reportedLateStore struct{ *file.Store }

func (s reportedLateStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	saved, err := s.Store.AppendEvent(ctx, req)
	if err == nil && (session.IsMirror(req.Event) || session.IsModelInvocationReceipt(req.Event)) {
		return nil, &session.CommittedError{Err: context.DeadlineExceeded}
	}
	return saved, err
}

func TestFailedMainTurnReplay(t *testing.T) {
	ctx := t.Context()
	cfg := file.Config{RootDir: t.TempDir()}
	records := file.NewStore(cfg)
	active, err := records.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	ref := active.SessionRef
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, err := appserver.NewSessionWorkbenchStore(ctx, db, records)
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	var live []eventstream.Envelope
	admit := func(turn string) *sessionWorkbenchObserver {
		t.Helper()
		o := &sessionWorkbenchObserver{ref: ref, store: store, events: records, diagnostics: slog.New(slog.NewTextHandler(&diag, nil)), TurnEventObserver: kernel.TurnEventObserverFunc(func(_ context.Context, e eventstream.Envelope) error {
			live = append(live, e)
			return nil
		})}
		if err := o.ObserveTurnAdmission(ctx, turn); err != nil {
			t.Fatal(err)
		}
		prompt := model.NewTextMessage(model.RoleUser, "identical input")
		_, err := records.AppendEvent(ctx, session.AppendEventRequest{SessionRef: ref, Event: &session.Event{Type: session.EventTypeUser, Visibility: session.VisibilityCanonical, Scope: &session.EventScope{TurnID: turn}, Message: &prompt}})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	a := admit("A")
	a.events = reportedLateStore{records}
	fail := eventstream.TurnFailed("live-handle", "live-run", "A", "PRIVATE_CAUSE", time.Now())
	fail.SessionID = ref.SessionID
	if err := a.ObserveTurnEvent(ctx, fail); err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].Position == nil || live[0].Position.Durable == nil || live[0].HandleID != fail.HandleID || live[0].RunID != fail.RunID {
		t.Fatalf("missing positioned live failure, diagnostics %s", diag.String())
	}
	b := admit("B")
	// A late callback cannot put A at the head of B's history.
	if err := a.ObserveTurnEvent(ctx, fail); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(diag.Bytes(), []byte("phase=failure_replay")) || !bytes.Contains(diag.Bytes(), []byte("elapsed_ms=")) || bytes.Contains(diag.Bytes(), []byte("PRIVATE_CAUSE")) {
		t.Fatal("missing or unsafe diagnostic")
	}
	unknown := eventstream.TurnLifecycle("h", "r", "B", eventstream.LifecycleStateUnknown, "", "", time.Now())
	unknown.SessionID = ref.SessionID
	if err := b.ObserveTurnEvent(ctx, unknown); err != nil {
		t.Fatal(err)
	}

	reopened := file.NewStore(cfg)
	read := func(v session.EventPageVisibility) []*session.Event {
		t.Helper()
		page, err := reopened.EventsPage(ctx, session.EventPageRequest{SessionRef: ref, Visibility: v})
		if err != nil || page.HasMore {
			t.Fatal("incomplete page", err)
		}
		return page.Events
	}
	events := read(session.EventPageClientReplay)
	if len(events) != 3 || events[2].Scope.TurnID != "B" || events[1].ID != live[0].EventID || events[1].Seq != live[0].Position.Durable.Seq ||
		!session.IsMirror(events[1]) || events[1].Scope.TurnID != "A" || events[1].Lifecycle == nil || events[1].Lifecycle.Status != "failed" {
		t.Fatal("lost or misattributed failure")
	}
	raw, err := json.Marshal(events[1])
	if err != nil || bytes.Contains(raw, []byte("PRIVATE_CAUSE")) || bytes.Contains(raw, []byte("live-")) || session.IsMainInvocationVisibleEvent(events[1]) {
		t.Fatal("private or model-visible failure")
	}
	history := read(session.EventPageCanonical)
	if len(history) != 2 || history[0].ID != events[0].ID || history[1].ID != events[2].ID {
		t.Fatal("mirror altered model history")
	}

	// A different runtime owns the fence even though the Turn ID matches.
	c := admit("C")
	if _, err := records.AcquireSessionFence(ctx, session.AcquireSessionFenceRequest{SessionRef: ref, OwnerID: "other"}); err != nil {
		t.Fatal(err)
	}
	diag.Reset()
	fail.TurnID = "C"
	if err := c.ObserveTurnEvent(ctx, fail); err != nil {
		t.Fatal(err)
	}
	last := live[len(live)-1]
	if last.TurnID != "C" || last.Position != nil || !bytes.Contains(diag.Bytes(), []byte("phase=failure_replay")) || !bytes.Contains(diag.Bytes(), []byte("elapsed_ms=")) || len(read(session.EventPageClientReplay)) != 4 {
		t.Fatal("denied mirror must preserve the live failure and diagnostic only")
	}
}
