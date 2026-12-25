package gatewayapp

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type stubRecoveryLifecycle struct {
	session.Lifecycle
	pages      map[string]session.SessionList
	listCalls  int
	listErrAt  int
	listErr    error
	cancelAt   int
	cancelFunc context.CancelFunc
}

func (s *stubRecoveryLifecycle) ListSessions(ctx context.Context, req session.ListSessionsRequest) (session.SessionList, error) {
	if err := ctx.Err(); err != nil {
		return session.SessionList{}, err
	}
	s.listCalls++
	if s.listErrAt > 0 && s.listCalls == s.listErrAt {
		return session.SessionList{}, s.listErr
	}
	if s.cancelAt > 0 && s.listCalls == s.cancelAt && s.cancelFunc != nil {
		s.cancelFunc()
	}
	return s.pages[req.Cursor], nil
}

type stubPriorHostRecovery struct {
	session.PriorHostFenceService
	results   map[string]error
	visited   []string
	onSession func(sessionID string)
}

func (s *stubPriorHostRecovery) RecoverCompactionReceipts(ctx context.Context, ref session.SessionRef, _ string) error {
	s.visited = append(s.visited, ref.SessionID)
	if s.onSession != nil {
		s.onSession(ref.SessionID)
	}
	if err, ok := s.results[ref.SessionID]; ok {
		return err
	}
	return ctx.Err()
}

func TestRecoverCompactionReceiptsContinuesAcrossPagesAggregatesAndStopsOnCancel(t *testing.T) {
	t.Parallel()

	t.Run("continues_across_pages_ignores_expected_errors_and_aggregates", func(t *testing.T) {
		t.Parallel()
		errS1 := errors.New("disk timeout on s1")
		errS5 := errors.New("lock busy on s5")
		lifecycle := &stubRecoveryLifecycle{
			pages: map[string]session.SessionList{
				"": {
					Sessions: []session.SessionSummary{
						{SessionRef: session.SessionRef{SessionID: "s1"}},
						{SessionRef: session.SessionRef{SessionID: "s2-unreadable"}},
						{SessionRef: session.SessionRef{SessionID: "s3-committed"}},
						{SessionRef: session.SessionRef{SessionID: "s4-ok"}},
					},
					NextCursor: "page-2",
				},
				"page-2": {
					Sessions: []session.SessionSummary{
						{SessionRef: session.SessionRef{SessionID: "s5"}},
						{SessionRef: session.SessionRef{SessionID: "s6-ok"}},
					},
				},
			},
		}
		recovery := &stubPriorHostRecovery{
			results: map[string]error{
				"s1":            errS1,
				"s2-unreadable": session.ErrUnreadableSession,
				"s3-committed":  &session.CommittedError{Err: errors.New("committed write reply lost")},
				"s4-ok":         nil,
				"s5":            errS5,
				"s6-ok":         nil,
			},
		}

		err := recoverCompactionReceipts(t.Context(), lifecycle, recovery, "host-1")
		wantVisited := []string{"s1", "s2-unreadable", "s3-committed", "s4-ok", "s5", "s6-ok"}
		if !slices.Equal(recovery.visited, wantVisited) {
			t.Fatalf("visited = %v, want %v", recovery.visited, wantVisited)
		}
		if !errors.Is(err, errS1) || !errors.Is(err, errS5) {
			t.Fatalf("aggregated error = %v, want both %v and %v", err, errS1, errS5)
		}
		if errors.Is(err, session.ErrUnreadableSession) || session.IsCommitted(err) {
			t.Fatalf("ignored errors leaked into aggregated error: %v", err)
		}
	})

	t.Run("stops_immediately_on_context_cancel_and_preserves_prior_errors", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errS1 := errors.New("s1 failure")
		lifecycle := &stubRecoveryLifecycle{
			pages: map[string]session.SessionList{
				"": {
					Sessions: []session.SessionSummary{
						{SessionRef: session.SessionRef{SessionID: "s1"}},
						{SessionRef: session.SessionRef{SessionID: "s2-cancels"}},
						{SessionRef: session.SessionRef{SessionID: "s3-never"}},
					},
					NextCursor: "page-2",
				},
				"page-2": {
					Sessions: []session.SessionSummary{{SessionRef: session.SessionRef{SessionID: "s4-never"}}},
				},
			},
		}
		recovery := &stubPriorHostRecovery{
			results: map[string]error{
				"s1":         errS1,
				"s2-cancels": context.Canceled,
			},
			onSession: func(id string) {
				if id == "s2-cancels" {
					cancel()
				}
			},
		}

		err := recoverCompactionReceipts(ctx, lifecycle, recovery, "host-1")
		wantVisited := []string{"s1", "s2-cancels"}
		if !slices.Equal(recovery.visited, wantVisited) {
			t.Fatalf("visited after cancel = %v, want %v", recovery.visited, wantVisited)
		}
		if lifecycle.listCalls != 1 {
			t.Fatalf("listCalls = %d, want 1 (must not advance to next page after cancel)", lifecycle.listCalls)
		}
		if !errors.Is(err, errS1) || !errors.Is(err, context.Canceled) {
			t.Fatalf("error after cancel = %v, want errS1 and context.Canceled", err)
		}
	})

	t.Run("stops_immediately_on_deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		lifecycle := &stubRecoveryLifecycle{
			pages: map[string]session.SessionList{
				"": {
					Sessions: []session.SessionSummary{
						{SessionRef: session.SessionRef{SessionID: "s1-timeout"}},
						{SessionRef: session.SessionRef{SessionID: "s2-never"}},
					},
					NextCursor: "page-2",
				},
			},
		}
		recovery := &stubPriorHostRecovery{
			results: map[string]error{
				"s1-timeout": context.DeadlineExceeded,
			},
		}

		err := recoverCompactionReceipts(t.Context(), lifecycle, recovery, "host-1")
		if !slices.Equal(recovery.visited, []string{"s1-timeout"}) {
			t.Fatalf("visited after deadline = %v, want [s1-timeout]", recovery.visited)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
}
