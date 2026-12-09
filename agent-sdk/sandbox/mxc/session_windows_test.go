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

func TestRepeatedDrainTimeoutStopsAndReleasesJob(t *testing.T) {
	var drains, stops, aborts int
	proc := process{
		wait:  func() (int, error) { return 0, nil },
		stop:  func() error { stops++; return nil },
		drain: func(context.Context) error { drains++; return context.DeadlineExceeded },
		abort: func() error { aborts++; return nil },
		close: func() {},
	}
	s := newSession("stuck-tree", sandbox.CommandRequest{}, filepath.Join(t.TempDir(), "receipt"), proc, false)
	go s.collect()
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("repeated drain timeout did not settle")
	}
	result, err := s.Result(t.Context())
	if drains != 2 || stops != 1 || aborts != 1 || result.ExitCode != -1 || !errors.Is(err, errProcessTreeDrainTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drains=%d stops=%d releases=%d result=%+v error=%v", drains, stops, aborts, result, err)
	}
}
