//go:build windows

package mxc

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"golang.org/x/sys/windows"
)

func TestTerminateWaitsForConcurrentOutputCallback(t *testing.T) {
	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseCallback) })
	s, stopped := outputCallbackSession(t, func(_ *session) {
		close(callbackStarted)
		<-releaseCallback
	})
	select {
	case <-callbackStarted:
	case <-time.After(time.Second):
		t.Fatal("output callback did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(ctx) }()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("Terminate did not stop the process")
	}
	select {
	case err := <-terminated:
		t.Fatalf("Terminate returned before the concurrent callback completed: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	release.Do(func() { close(releaseCallback) })
	select {
	case err := <-terminated:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Terminate did not observe process completion")
	}
	if status, _ := s.Status(ctx); status.Running {
		t.Fatal("Terminate returned before terminal status")
	}
}

func TestTerminateFromOutputCallbackCanReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	terminated := make(chan error, 1)
	s, _ := outputCallbackSession(t, func(s *session) { terminated <- s.Terminate(ctx) })
	select {
	case err := <-terminated:
		if err != nil {
			t.Fatalf("Terminate from callback: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Terminate waited for its own callback")
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		t.Fatal("session did not settle after callback")
	}
}

func outputCallbackSession(t *testing.T, callback func(*session)) (*session, <-chan struct{}) {
	t.Helper()
	stopped := make(chan struct{})
	var stop sync.Once
	input, output := io.Pipe()
	proc := process{
		stdout: input,
		wait:   func() (int, error) { <-stopped; return 0, nil },
		stop:   func() error { stop.Do(func() { close(stopped) }); return nil },
		drain:  func(context.Context) error { return nil },
		close:  func() {},
	}
	proc.cancel = func() (bool, error) { return true, proc.stop() }
	s := newSession("callback", sandbox.CommandRequest{}, filepath.Join(t.TempDir(), "receipt"), proc, false)
	s.onOutput = func(sandbox.OutputChunk) { callback(s) }
	t.Cleanup(func() {
		_ = proc.stop()
		_ = output.Close()
	})
	go s.collect()
	go func() {
		_, _ = io.WriteString(output, "output")
		_ = output.Close()
	}()
	return s, stopped
}

func TestFeedPreservesExitWhenInputCloses(t *testing.T) {
	for _, pipeErr := range []error{
		os.ErrClosed, io.ErrClosedPipe, syscall.EPIPE,
		windows.ERROR_BROKEN_PIPE, windows.ERROR_NO_DATA, windows.ERROR_PIPE_NOT_CONNECTED,
	} {
		t.Run(pipeErr.Error(), func(t *testing.T) {
			input := &closedInput{err: &os.PathError{Op: "write", Path: "stdin", Err: pipeErr}}
			proc := process{
				stdin: input,
				wait:  func() (int, error) { return 0, nil },
				stop:  func() error { t.Error("closed input stopped the process"); return nil },
				drain: func(context.Context) error { return nil },
				close: func() {},
			}
			path := filepath.Join(t.TempDir(), "receipt")
			if err := os.WriteFile(path, []byte(`{"exit_code":19}`), 0o600); err != nil {
				t.Fatal(err)
			}
			s := newSession("closed-input", sandbox.CommandRequest{}, path, proc, false)
			s.feed([]byte("input"), false)
			s.collect()
			result, err := s.Result(t.Context())
			if !input.closed || result.ExitCode != 19 || !sandbox.IsCommandExit(err) {
				t.Fatalf("closed input: closed=%v, result=%+v, error=%v", input.closed, result, err)
			}
		})
	}
}

type closedInput struct {
	err    error
	closed bool
}

func (p *closedInput) Write([]byte) (int, error) { return 0, p.err }

func (p *closedInput) Close() error {
	p.closed = true
	return nil
}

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
	proc.cancel = func() (bool, error) { return true, proc.stop() }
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

func TestDrainFailureRetainsJobUntilConfirmedExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"permanent error", errors.Join(context.DeadlineExceeded, errors.New("Job member query failed")), 1},
		{"repeated timeouts", context.DeadlineExceeded, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			waiting, confirmed, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var proof, pending sync.Once
			defer proof.Do(func() { close(confirmed) })
			drains := 0
			proc := process{
				wait: func() (int, error) { return 0, nil },
				stop: func() error { return nil },
				drain: func(context.Context) error {
					drains++
					return tc.err
				},
				waitTree: func(ctx context.Context) error {
					pending.Do(func() { close(waiting) })
					select {
					case <-confirmed:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
				closeJob: func() error { close(released); return nil },
				close:    func() {},
			}
			s := newSession("pending-tree", sandbox.CommandRequest{}, filepath.Join(t.TempDir(), "receipt"), proc, false)
			go s.collect()
			select {
			case <-waiting:
			case <-time.After(time.Second):
				t.Fatal("session failed to keep observing the Job")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*processDrainTimeout)
			defer cancel()
			if err := s.Terminate(ctx); !errors.Is(err, sandbox.ErrSessionExitPending) {
				t.Fatalf("Terminate pending Job: %v", err)
			}
			status, _ := s.Status(t.Context())
			if !status.Running || status.Outcome != "" || drains != tc.want {
				t.Fatalf("status=%+v, drain calls=%d", status, drains)
			}
			select {
			case <-released:
				t.Fatal("Job released before observed exit")
			default:
			}
			proof.Do(func() { close(confirmed) })
			select {
			case <-s.done:
			case <-time.After(time.Second):
				t.Fatal("session did not settle after exit evidence")
			}
			status, _ = s.Status(t.Context())
			if status.Running || status.Outcome != sandbox.SessionOutcomeUnknown {
				t.Fatalf("post-cleanup status = %+v", status)
			}
			select {
			case <-released:
			default:
				t.Fatal("Job not released after exit proof")
			}
		})
	}
}

func TestSyncRunBoundsCleanupWithCommandTimeout(t *testing.T) {
	restored, released, reclaimed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var restore sync.Once
	defer restore.Do(func() { close(restored) })
	queryErr := errors.New("Job query unavailable")
	runs := 0
	proc := process{
		wait:  func() (int, error) { runs++; return 0, nil },
		stop:  func() error { return nil },
		drain: func(context.Context) error { return queryErr },
		waitTree: func(context.Context) error {
			select {
			case <-restored:
				return nil
			default:
				return queryErr
			}
		},
		closeJob: func() error { close(released); return nil },
		close:    func() {},
	}
	s := newSession("sync-timeout", sandbox.CommandRequest{Timeout: 100 * time.Millisecond}, filepath.Join(t.TempDir(), "receipt"), proc, false)
	r := &runtimeState{sessions: map[string]*session{s.ref.SessionID: s}}
	go func() { r.collect(s, true); close(reclaimed) }()
	waited := make(chan error, 1)
	go func() {
		_, err := waitForResult(context.Background(), s) // Run's original caller set only CommandRequest.Timeout.
		waited <- err
	}()
	select {
	case err := <-waited:
		if !errors.Is(err, sandbox.ErrSessionExitPending) || !errors.Is(err, queryErr) {
			t.Fatalf("Run result during Job query failure: %v", err)
		}
	case <-time.After(3 * processDrainTimeout):
		t.Fatal("Run did not return within its cleanup budget")
	}
	if original, err := r.OpenSession(s.ref.SessionID); err != nil || original != s {
		t.Fatalf("original Run session = %v, %v", original, err)
	}
	select {
	case <-released:
		t.Fatal("Run released the Job before query recovery")
	default:
	}
	restore.Do(func() { close(restored) })
	select {
	case <-reclaimed:
	case <-time.After(time.Second):
		t.Fatal("original Run session did not settle after query recovery")
	}
	select {
	case <-released:
	default:
		t.Fatal("settled Run did not release the Job")
	}
	if runs != 1 {
		t.Fatalf("Run executed %d times, want one", runs)
	}
}
