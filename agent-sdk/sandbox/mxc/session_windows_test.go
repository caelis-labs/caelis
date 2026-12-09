//go:build windows

package mxc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

func TestCanceledRunReclaimsSessionAfterLateExit(t *testing.T) {
	exited := make(chan struct{})
	reclaimed := make(chan struct{})
	attempts := 0
	proc := process{
		wait: func() (int, error) { <-exited; return 0, nil },
		stop: func() error { return nil },
		drain: func(context.Context) error {
			attempts++
			if attempts == 1 {
				return context.DeadlineExceeded
			}
			return nil
		},
		close: func() {},
	}
	s := newSession("late", sandbox.CommandRequest{}, filepath.Join(t.TempDir(), "receipt"), proc, false)
	r := &runtimeState{sessions: map[string]*session{s.ref.SessionID: s}}
	go func() { r.collect(s, true); close(reclaimed) }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	err := s.Terminate(ctx)
	close(exited)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Terminate before child exit = %v", err)
	}
	select {
	case <-reclaimed:
	case <-time.After(time.Second):
		t.Fatal("late child exit did not settle")
	}
	if _, err := r.OpenSession(s.ref.SessionID); err == nil {
		t.Fatal("settled sync session is still registered")
	}
	if attempts != 2 {
		t.Fatalf("drain attempts = %d, want timeout and successful retry", attempts)
	}
}

func TestPermanentDrainFailureSettlesWithoutRetry(t *testing.T) {
	failure := errors.New("job handle close failed")
	calls := 0
	aborted := false
	proc := process{
		wait: func() (int, error) { return 0, nil },
		stop: func() error { return nil },
		drain: func(context.Context) error {
			calls++
			return errors.Join(context.DeadlineExceeded, failure)
		},
		abort: func() error { aborted = true; return nil },
		close: func() {},
	}
	path := filepath.Join(t.TempDir(), "receipt")
	if err := os.WriteFile(path, []byte(`{"exit_code":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newSession("failed-drain", sandbox.CommandRequest{}, path, proc, false)
	go s.collect()
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("permanent drain failure did not settle")
	}
	result, err := s.Result(t.Context())
	if calls != 1 || !aborted || !errors.Is(err, failure) || sandbox.IsCommandExit(err) {
		t.Fatalf("drain attempts=%d, released=%v, result=%+v, error=%v", calls, aborted, result, err)
	}
}
