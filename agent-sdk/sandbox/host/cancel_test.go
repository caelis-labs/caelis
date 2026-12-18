package host

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

// Keep an extra writer open past the root wait, as an inherited pipe does.
// The wait error also exercises a missing receipt after a successful stop.
func TestHostSessionPendingExitPreservesDiagnostic(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	requested, draining := make(chan struct{}), make(chan struct{})
	waitErr := errors.New("missing root receipt")
	s := &hostSession{
		ref:     sandbox.SessionRef{Backend: sandbox.BackendHost, SessionID: "exec-held"},
		running: true, done: make(chan struct{}), outputSignal: make(chan struct{}),
		process: hostProcess{
			terminate: func() error { close(requested); return nil },
			wait:      func() (int, error) { <-requested; return -1, waitErr },
			drain:     func() error { close(draining); return nil },
		},
	}
	s.wg.Add(1)
	go s.readStream(reader, "stdout")
	go s.waitForExit()
	if _, err := io.WriteString(writer, "started"); err != nil {
		t.Fatal(err)
	}
	if err := s.Terminate(ctx); !errors.Is(err, sandbox.ErrSessionExitPending) {
		t.Fatalf("held writer: %v", err)
	}
	select {
	case <-draining:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if status, err := s.Status(ctx); err != nil || !status.Running || status.Outcome != "" {
		t.Fatalf("premature exit: %+v, %v", status, err)
	}
	if _, err := io.WriteString(writer, " tail"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	status, err := s.Wait(ctx, time.Second)
	if err != nil || status.Running || status.Outcome != sandbox.SessionOutcomeUnknown || status.ExitCode != -1 {
		t.Fatalf("wait = %+v, %v", status, err)
	}
	if err := s.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := s.Result(ctx)
	if !errorcode.Is(err, errorcode.UnknownOutcome) || !errors.Is(err, waitErr) || !strings.Contains(err.Error(), s.ref.SessionID) || result.Stdout != "started tail" {
		t.Fatalf("result=%+v, %v", result, err)
	}
}

// The root exit is known, but cleanup of descendants is not. Do not turn a
// zero exit code into success or lose the diagnostic behind the public code.
func TestHostSessionCleanupFailureAfterSuccessfulExit(t *testing.T) {
	failure := errors.New("fixture cleanup failed")
	draining, release := make(chan struct{}), make(chan struct{})
	s := &hostSession{
		ref:     sandbox.SessionRef{Backend: sandbox.BackendHost, SessionID: "exec-cleanup"},
		running: true, done: make(chan struct{}), outputSignal: make(chan struct{}),
		process: hostProcess{
			wait:  func() (int, error) { return 0, nil },
			drain: func() error { close(draining); <-release; return failure },
		},
	}
	go s.waitForExit()
	<-draining
	pending, err := s.Status(t.Context())
	close(release)
	if err != nil || !pending.Running {
		t.Fatalf("completed before cleanup: %+v %v", pending, err)
	}
	<-s.done
	status, err := s.Status(t.Context())
	if err != nil || status.Running || status.ExitCode != 0 || status.Outcome != sandbox.SessionOutcomeUnknown {
		t.Fatalf("terminal status: %+v %v", status, err)
	}
	result, err := s.Result(t.Context())
	if result.ExitCode != 0 || !errors.Is(err, failure) || !errorcode.Is(err, errorcode.UnknownOutcome) {
		t.Fatalf("lost cleanup evidence: exit=%d error=%v", result.ExitCode, err)
	}
}
