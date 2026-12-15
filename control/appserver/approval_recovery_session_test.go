package appserver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
)

type pausedStartupStore struct {
	*sessionfile.Store
	list, resume chan struct{}
	checks       atomic.Int32
}

func (s *pausedStartupStore) ListSessions(ctx context.Context, req session.ListSessionsRequest) (session.SessionList, error) {
	close(s.list)
	select {
	case <-ctx.Done():
		return session.SessionList{}, ctx.Err()
	case <-s.resume:
	}
	return s.Store.ListSessions(ctx, req)
}

func (s *pausedStartupStore) PendingApprovalsForSession(ctx context.Context, ref session.SessionRef) ([]session.PendingApproval, error) {
	s.checks.Add(1)
	return s.Store.PendingApprovalsForSession(ctx, ref)
}

func TestApprovalRecoveryGateSettlesTargetBeforeStartupScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	files, prior := sessionfile.NewStoreWithPriorHostFences(sessionfile.Config{RootDir: t.TempDir()}, allowPriorHostFence)
	store := &pausedStartupStore{Store: files, list: make(chan struct{}), resume: make(chan struct{})}
	active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "user"})
	if err != nil {
		t.Fatal(err)
	}
	request := func(owner, id string) session.SessionFence {
		t.Helper()
		fence, err := files.AcquireSessionFence(ctx, session.AcquireSessionFenceRequest{SessionRef: active.SessionRef, OwnerID: owner})
		if err != nil {
			t.Fatal(err)
		}
		_, err = files.AppendEvent(ctx, session.AppendEventRequest{
			SessionRef: active.SessionRef, MutationGuard: session.RuntimeMutationGuard(session.ContextWithRuntimeFence(ctx, fence)),
			Event: &session.Event{Type: session.EventTypeCustom, Visibility: session.VisibilityMirror, ApprovalRequestID: id,
				Protocol: &session.EventProtocol{Method: session.ProtocolMethodRequestPermission, Permission: &session.ProtocolApproval{ToolCall: session.ProtocolToolCall{ID: "call-" + id, Name: "Write"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return fence
	}
	request("prior-host", "old")
	gate := NewApprovalRecoveryGate(ApprovalRecoveryGateConfig{Store: store, FenceOwnerID: "current-host", PriorHostFences: testPriorHostFenceReplacer{fences: prior}})
	defer gate.Close()
	gate.Start(ctx)
	select {
	case <-store.list:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := gate.WaitSession(ctx, active.SessionRef); err != nil {
		t.Fatal(err)
	}
	page, err := files.EventsPage(ctx, session.EventPageRequest{SessionRef: active.SessionRef, Visibility: session.EventPageClientReplay})
	if err != nil || len(page.Events) != 2 || page.Events[1].Lifecycle == nil || page.Events[1].Lifecycle.Reason != "startup_recovery" {
		t.Fatalf("target opened before recovery: events=%d err=%v", len(page.Events), err)
	}
	current := request("current-host", "new")
	close(store.resume)
	if err := gate.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := files.PendingApprovalsForSession(ctx, active.SessionRef)
	if err != nil || len(pending) != 1 || pending[0].Request.ApprovalRequestID != "new" || store.checks.Load() != 1 {
		t.Fatalf("startup revisited an admitted session: pending=%d checks=%d err=%v", len(pending), store.checks.Load(), err)
	}
	if err := files.ReleaseSessionFence(ctx, session.SessionFenceReleaseRequest(current)); err != nil {
		t.Fatal(err)
	}
}

type failingRecoveryTarget struct {
	*sessionfile.Store
	failed string
	err    error
}

func (s failingRecoveryTarget) PendingApprovalsForSession(ctx context.Context, ref session.SessionRef) ([]session.PendingApproval, error) {
	if ref.SessionID == s.failed {
		return nil, s.err
	}
	return s.Store.PendingApprovalsForSession(ctx, ref)
}

func TestApprovalRecoveryGateScopesStoreFailureToTarget(t *testing.T) {
	files := sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir()})
	start := func() session.SessionRef {
		active, err := files.StartSession(t.Context(), session.StartSessionRequest{AppName: "app", UserID: "user"})
		if err != nil {
			t.Fatal(err)
		}
		return active.SessionRef
	}
	good, bad := start(), start()
	failure := errors.New("isolated pending index failure")
	gate := NewApprovalRecoveryGate(ApprovalRecoveryGateConfig{Store: failingRecoveryTarget{files, bad.SessionID, failure}})
	defer gate.Close()
	if err := gate.Wait(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("full sweep=%v", err)
	}
	if err := gate.WaitSession(t.Context(), bad); !errors.Is(err, failure) {
		t.Fatalf("failed target=%v", err)
	}
	if err := gate.WaitSession(t.Context(), good); err != nil {
		t.Fatalf("healthy peer=%v", err)
	}
}

// A newly created Session can start its own recovery after the startup
// snapshot was captured, while the Host is still walking other Sessions.
type overlappingRecoveryStore struct {
	*sessionfile.Store
	snapshot, started, resume chan struct{}
	checks                    atomic.Int32
}

func (s *overlappingRecoveryStore) ListSessions(ctx context.Context, req session.ListSessionsRequest) (session.SessionList, error) {
	list, err := s.Store.ListSessions(ctx, req)
	close(s.snapshot)
	select {
	case <-ctx.Done():
		return session.SessionList{}, ctx.Err()
	case <-s.started:
		return list, err
	}
}

func (s *overlappingRecoveryStore) PendingApprovalsForSession(ctx context.Context, ref session.SessionRef) ([]session.PendingApproval, error) {
	if s.checks.Add(1) == 1 {
		close(s.started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.resume:
			return nil, context.DeadlineExceeded
		}
	}
	return s.Store.PendingApprovalsForSession(ctx, ref)
}

func TestApprovalRecoveryGateKeepsInFlightTargetAfterScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := &overlappingRecoveryStore{Store: sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir()}), snapshot: make(chan struct{}), started: make(chan struct{}), resume: make(chan struct{})}
	gate := NewApprovalRecoveryGate(ApprovalRecoveryGateConfig{Store: store})
	defer gate.Close()
	gate.Start(ctx)
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-store.snapshot:
	}
	create := func() session.SessionRef {
		t.Helper()
		active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "user"})
		if err != nil {
			t.Fatal(err)
		}
		return active.SessionRef
	}
	target, peer := create(), create()
	first := make(chan error, 1)
	go func() { first <- gate.WaitSession(ctx, target) }()
	if err := gate.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := gate.WaitSession(ctx, peer); err != nil {
		t.Fatalf("unrelated target waited on recovery: %v", err)
	}
	wait, stop := context.WithTimeout(ctx, 80*time.Millisecond)
	defer stop()
	if err := gate.WaitSession(wait, target); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second waiter bypassed active recovery: %v", err)
	}
	close(store.resume)
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case err := <-first:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first recovery=%v", err)
		}
	}
	for range 2 {
		if err := gate.WaitSession(ctx, target); err != nil || store.checks.Load() != 2 {
			t.Fatalf("target must retry once after failure: checks=%d err=%v", store.checks.Load(), err)
		}
	}
}
