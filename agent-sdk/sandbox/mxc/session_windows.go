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
	"sync"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/consoleoutput"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/executil"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winproc"
)

type process struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
	wait   func() (int, error)
	stop   func() error
	drain  func(context.Context) error
	close  func()
	abort  func() error
}

func startProcess(cmd *exec.Cmd, tty, input bool) (process, error) {
	if tty {
		p, err := winproc.StartConPTY(winproc.ConPTYConfig{Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env})
		if err != nil {
			return process{}, err
		}
		return process{stdin: p.Input(), stdout: p.Output(), wait: p.Wait, stop: p.Terminate, drain: p.DrainJob, close: p.CloseAfterExit}, nil
	}
	p, err := winproc.StartJobProcess(winproc.JobProcessConfig{Application: cmd.Path, Args: cmd.Args[1:], Dir: cmd.Dir, Env: cmd.Env, Stdin: input})
	if err != nil {
		return process{}, err
	}
	return process{stdin: p.Input(), stdout: p.Stdout(), stderr: p.Stderr(), wait: p.WaitRoot, stop: p.Terminate, drain: p.DrainAndClose, abort: p.CloseJob, close: func() {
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
	done      chan struct{}
	callback  atomic.Int32
	mu        sync.Mutex
	signal    chan struct{}
	stdout    []byte
	stderr    []byte
	cursor    sandbox.OutputCursor
	started   time.Time
	updated   time.Time
	settled   bool
	exit      int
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
		done: make(chan struct{}), signal: make(chan struct{}), exit: -1,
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
		timer = time.AfterFunc(s.timeout, func() { _ = s.stop(context.DeadlineExceeded) })
	}
	_, waitErr := s.proc.wait()
	if timer != nil {
		timer.Stop()
	}
	var drainErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		drainErr = s.proc.drain(ctx)
		cancel()
		if !drainTimedOut(drainErr) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if drainErr != nil {
		if s.proc.abort != nil {
			drainErr = errors.Join(drainErr, s.proc.abort())
		}
		for _, pipe := range []io.ReadCloser{s.proc.stdout, s.proc.stderr} {
			if pipe != nil {
				_ = pipe.Close()
			}
		}
	}
	s.proc.close()
	readers.Wait()
	receipt, err := s.readReceipt(waitErr)
	s.mu.Lock()
	switch {
	case drainErr != nil:
		s.cleanup = fmt.Errorf("MXC process tree cleanup: %w", drainErr)
		err = errors.Join(s.stopCause, s.cleanup)
	case s.stopCause != nil:
		err = errors.Join(s.stopCause, err)
	default:
		s.exit = receipt.ExitCode
	}
	s.err = err
	s.settled = true
	s.updated = time.Now()
	close(s.signal)
	close(s.done)
	s.mu.Unlock()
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
		return receipt{ExitCode: -1}, errors.Join(fmt.Errorf("MXC did not report a command exit"), waitErr)
	}
	if result.Error != "" {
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
		s.callback.Add(1)
		s.onOutput(sandbox.OutputChunk{Stream: name, Text: string(chunk), Cursor: marker})
		s.callback.Add(-1)
	}
}

func (s *session) feed(data []byte, eof bool) {
	if _, err := s.proc.stdin.Write(data); err != nil {
		_ = s.stop(err)
	}
	if eof {
		_ = s.proc.stdin.Close()
	}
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
		SupportsInput: s.tty && !s.settled, ExitCode: s.exit, StartedAt: s.started, UpdatedAt: s.updated}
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
		return result, fmt.Errorf("MXC session is still running")
	}
	if s.err != nil {
		result.Error = s.err.Error()
	}
	return result, s.err
}

func (s *session) stop(cause error) error {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return nil
	}
	if s.stopCause == nil {
		s.stopCause = cause
	}
	s.mu.Unlock()
	return s.proc.stop()
}

func (s *session) Terminate(ctx context.Context) error {
	err := s.stop(context.Canceled)
	if s.callback.Load() != 0 {
		return err
	}
	select {
	case <-s.done:
		return s.cleanup
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}
