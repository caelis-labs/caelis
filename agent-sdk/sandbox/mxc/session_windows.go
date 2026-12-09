//go:build windows

package mxc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/consoleoutput"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/executil"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winproc"
	"golang.org/x/sys/windows"
)

const processDrainTimeout = 2 * time.Second

var errProcessTreeDrainTimeout = errors.New("process tree remained active after the drain retry")

type process struct {
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	stderr   io.ReadCloser
	wait     func() (int, error)
	stop     func() error
	cancel   func() (bool, error)
	drain    func(context.Context) error
	waitTree func(context.Context) error
	close    func()
	closeJob func() error
}

func startProcess(cmd *exec.Cmd, tty, input bool) (process, error) {
	if tty {
		p, err := winproc.StartConPTY(winproc.ConPTYConfig{Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env})
		if err != nil {
			return process{}, err
		}
		return process{stdin: p.Input(), stdout: p.Output(), wait: p.Wait, stop: p.Terminate, cancel: p.TerminateRunningRoot,
			drain: p.DrainJob, waitTree: p.WaitTreeExit, close: p.CloseAfterExit, closeJob: p.CloseJob}, nil
	}
	p, err := winproc.StartJobProcess(winproc.JobProcessConfig{Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env, Stdin: input})
	if err != nil {
		return process{}, err
	}
	return process{stdin: p.Input(), stdout: p.Stdout(), stderr: p.Stderr(), wait: p.WaitRoot, stop: p.Terminate, cancel: p.TerminateRunningRoot,
		drain: p.DrainAndClose, waitTree: p.WaitTreeExit, closeJob: p.CloseJob, close: func() {
			if in := p.Input(); in != nil {
				_ = in.Close()
			}
		}}, nil
}

type session struct {
	ref       sandbox.SessionRef
	terminal  sandbox.TerminalRef
	proc      process
	tty       bool
	timeout   time.Duration
	onOutput  func(sandbox.OutputChunk)
	path      string
	bounded   bool
	rootDone  chan struct{}
	done      chan struct{}
	mu        sync.Mutex
	callbacks map[uint32]struct{}
	signal    chan struct{}
	stdout    []byte
	stderr    []byte
	cursor    sandbox.OutputCursor
	started   time.Time
	updated   time.Time
	settled   bool
	exit      int
	outcome   sandbox.SessionOutcome
	err       error
	cleanup   error
	stopCause error
}

func newSession(id string, req sandbox.CommandRequest, path string, proc process, bounded bool) *session {
	now := time.Now()
	return &session{
		ref:      sandbox.SessionRef{Backend: sandbox.BackendWindowsMXC, SessionID: id},
		terminal: sandbox.TerminalRef{Backend: sandbox.BackendWindowsMXC, SessionID: id, TerminalID: id},
		tty:      req.TTY, timeout: req.Timeout, onOutput: req.OnOutput,
		proc: proc, path: path, bounded: bounded, started: now, updated: now,
		rootDone: make(chan struct{}), done: make(chan struct{}), signal: make(chan struct{}), exit: -1,
	}
}

func (s *session) collect() {
	var readers sync.WaitGroup
	for name, pipe := range map[string]io.ReadCloser{"stdout": s.proc.stdout, "stderr": s.proc.stderr} {
		if pipe != nil {
			readers.Go(func() { s.read(name, pipe) })
		}
	}
	var timer *time.Timer
	if s.timeout > 0 {
		timer = time.AfterFunc(time.Until(s.started.Add(s.timeout)), func() { _ = s.stop(context.DeadlineExceeded) })
	}
	_, waitErr := s.proc.wait()
	close(s.rootDone)
	if timer != nil {
		timer.Stop()
	}
	s.drainTree()
	var closeErr error
	if s.proc.closeJob != nil {
		closeErr = s.proc.closeJob()
	}
	s.proc.close()
	readers.Wait()
	receipt, err := s.readReceipt(waitErr)
	s.mu.Lock()
	s.cleanup = nil
	s.exit, s.outcome = receipt.ExitCode, receipt.Outcome
	switch {
	case receipt.Outcome == sandbox.SessionOutcomeFailed:
		// A confirmed startup failure remains authoritative.
	case errors.Is(s.stopCause, context.Canceled) && receipt.ExitCode < 0:
		s.outcome = sandbox.SessionOutcomeCancelled
		err = s.stopCause
	case s.stopCause != nil && !errors.Is(s.stopCause, context.Canceled):
		s.exit, s.outcome = -1, sandbox.SessionOutcomeFailed
		err = errors.Join(s.stopCause, err)
	}
	if closeErr != nil {
		s.cleanup = fmt.Errorf("release MXC Job: %w", closeErr)
		if s.outcome == "" {
			s.outcome = sandbox.SessionOutcomeFailed
		}
		err = errors.Join(err, s.cleanup)
	}
	s.err = err
	s.settled = true
	s.updated = time.Now()
	close(s.signal)
	close(s.done)
	s.mu.Unlock()
}

func (s *session) drainTree() {
	drain := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), processDrainTimeout)
		defer cancel()
		return s.proc.drain(ctx)
	}
	err := drain()
	if drainTimedOut(err) {
		_ = s.proc.stop()
		err = drain()
		if drainTimedOut(err) {
			err = errProcessTreeDrainTimeout
		}
	}
	if err == nil {
		return
	}
	// Keep the original Job and Session addressable while the caller can
	// return. Releasing the Job would discard the evidence of tree exit.
	s.mu.Lock()
	s.cleanup = fmt.Errorf("MXC process tree exit pending: %w", err)
	s.mu.Unlock()
	for {
		_ = s.proc.stop()
		ctx, cancel := context.WithTimeout(context.Background(), processDrainTimeout)
		err := s.proc.waitTree(ctx)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func drainTimedOut(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !drainTimedOut(cause) {
				return false
			}
		}
		return len(joined.Unwrap()) > 0
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func (s *session) readReceipt(waitErr error) (receipt, error) {
	defer os.Remove(s.path)
	result := receipt{ExitCode: -1}
	data, err := os.ReadFile(s.path)
	if err != nil || json.Unmarshal(data, &result) != nil || (result.Error == "" && result.ExitCode < 0) {
		return receipt{ExitCode: -1, Outcome: sandbox.SessionOutcomeUnknown}, errors.Join(fmt.Errorf("MXC did not report a command exit"), waitErr)
	}
	if result.Error != "" {
		if result.Outcome != sandbox.SessionOutcomeFailed {
			result.Outcome = sandbox.SessionOutcomeUnknown
		}
		return result, errors.New(result.Error)
	}
	if result.ExitCode != 0 {
		return result, sandbox.MarkCommandExit(fmt.Errorf("process exited with code %d", result.ExitCode))
	}
	return result, nil
}

func (s *session) read(name string, pipe io.ReadCloser) {
	defer pipe.Close()
	var decoder consoleoutput.ConsoleOutputDecoder
	var total int
	buffer := make([]byte, 8192)
	for {
		n, err := pipe.Read(buffer)
		if n > 0 {
			if s.bounded {
				total += n
				if total > sandbox.CommandOutputLimit {
					_ = s.stop(sandbox.ErrCommandOutputLimit)
				}
			}
			s.publish(name, decoder.Decode(buffer[:n]))
		}
		if err != nil {
			s.publish(name, decoder.Flush())
			return
		}
	}
}

func (s *session) publish(name string, chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	s.mu.Lock()
	out, cursor := &s.stdout, &s.cursor.Stdout
	if name == "stderr" {
		out, cursor = &s.stderr, &s.cursor.Stderr
	}
	*out = consoleoutput.AppendCappedBytes(*out, chunk, 1024*1024)
	*cursor += int64(len(chunk))
	marker := *cursor
	s.updated = time.Now()
	close(s.signal)
	s.signal = make(chan struct{})
	s.mu.Unlock()
	if s.onOutput != nil {
		s.emitOutput(sandbox.OutputChunk{Stream: name, Text: string(chunk), Cursor: marker})
	}
}

func (s *session) emitOutput(chunk sandbox.OutputChunk) {
	// The reader waits for this callback before publishing completion. Pin
	// the callback so a reentrant Terminate can recognize its own thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	thread := windows.GetCurrentThreadId()
	s.mu.Lock()
	if s.callbacks == nil {
		s.callbacks = make(map[uint32]struct{}, 2)
	}
	s.callbacks[thread] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.callbacks, thread)
		s.mu.Unlock()
	}()
	s.onOutput(chunk)
}

func (s *session) feed(data []byte, eof bool) {
	_, err := s.proc.stdin.Write(data)
	if eof || err != nil {
		_ = s.proc.stdin.Close()
	}
	if err != nil && !inputPipeClosed(err) {
		_ = s.stop(err)
	}
}

func inputPipeClosed(err error) bool {
	return errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED)
}

func (s *session) Ref() sandbox.SessionRef { return s.ref }

func (s *session) Terminal() sandbox.TerminalRef { return s.terminal }

func (s *session) WriteInput(ctx context.Context, input []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.tty || s.proc.stdin == nil {
		return fmt.Errorf("MXC session does not accept input")
	}
	_, err := s.proc.stdin.Write(input)
	return err
}

func (s *session) ReadOutput(_ context.Context, stdout, stderr int64) ([]byte, []byte, int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, outAt := consoleoutput.CappedOutputSince(s.stdout, s.cursor.Stdout, stdout)
	errOut, errAt := consoleoutput.CappedOutputSince(s.stderr, s.cursor.Stderr, stderr)
	return out, errOut, outAt, errAt, nil
}

func (s *session) AwaitOutput(ctx context.Context, cursor sandbox.OutputCursor) (sandbox.OutputObservation, error) {
	result, err := executil.AwaitOutput(ctx, cursor, func() executil.OutputSnapshot[sandbox.SessionStatus] {
		s.mu.Lock()
		defer s.mu.Unlock()
		return executil.OutputSnapshot[sandbox.SessionStatus]{Signal: s.signal, Published: s.cursor, Available: s.cursor, Terminal: s.settled, Status: s.statusLocked()}
	})
	return sandbox.OutputObservation{Cursor: result.Cursor, Status: result.Status}, err
}

func (s *session) statusLocked() sandbox.SessionStatus {
	return sandbox.SessionStatus{SessionRef: s.ref, Terminal: s.terminal, Running: !s.settled,
		SupportsInput: s.tty && !s.rootExited() && s.stopCause == nil && !s.settled,
		ExitCode:      s.exit, Outcome: s.outcome, StartedAt: s.started, UpdatedAt: s.updated}
}

func (s *session) Status(_ context.Context) (sandbox.SessionStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked(), nil
}

func (s *session) Wait(ctx context.Context, timeout time.Duration) (sandbox.SessionStatus, error) {
	if timeout <= 0 {
		return s.Status(ctx)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
	case <-ctx.Done():
		return sandbox.SessionStatus{}, ctx.Err()
	}
	return s.Status(ctx)
}

func (s *session) Result(_ context.Context) (sandbox.CommandResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := sandbox.CommandResult{Route: sandbox.RouteSandbox, Backend: sandbox.BackendWindowsMXC, ExitCode: s.exit,
		Stdout: string(s.stdout), Stderr: string(s.stderr)}
	if !s.settled {
		err := errors.Join(sandbox.ErrSessionExitPending, s.cleanup)
		result.Error = err.Error()
		return result, err
	}
	if s.err != nil {
		result.Error = s.err.Error()
	}
	return result, s.err
}

func (s *session) rootExited() bool {
	select {
	case <-s.rootDone:
		return true
	default:
		return false
	}
}

func (s *session) stop(cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || (errors.Is(cause, context.DeadlineExceeded) && s.rootExited()) {
		return nil
	}
	err := s.proc.stop()
	if s.stopCause == nil {
		s.stopCause = cause
	}
	return err
}

func (s *session) requestCancel() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rootExited() || errors.Is(s.stopCause, context.Canceled) {
		return nil
	}
	requested, err := s.proc.cancel()
	if requested && s.stopCause == nil {
		s.stopCause = context.Canceled
	}
	return err
}

func (s *session) Terminate(ctx context.Context) error {
	err := s.requestCancel()
	if s.inOutputCallback() {
		return err
	}
	timer := time.NewTimer(processDrainTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return s.cleanup
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	case <-timer.C:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.settled {
			return s.cleanup
		}
		if err != nil {
			return errors.Join(err, s.cleanup)
		}
		return errors.Join(sandbox.ErrSessionExitPending, s.cleanup)
	}
}

func (s *session) inOutputCallback() bool {
	if s.onOutput == nil {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, active := s.callbacks[windows.GetCurrentThreadId()]
	return active
}
