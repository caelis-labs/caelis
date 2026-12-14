package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/memory"
)

func TestFencePhaseDiagnosticsRecordOnlyPhaseDurationAndClassification(t *testing.T) {
	var output bytes.Buffer
	base := time.Unix(1_000, 0)
	now := base
	diagnostics := &fencePhaseDiagnostics{
		logger: slog.New(slog.NewJSONHandler(&output, nil)),
		now:    func() time.Time { return now },
		slow:   time.Second,
	}

	diagnostics.observe(context.Background(), "acquire", base, nil)
	if output.Len() != 0 {
		t.Fatalf("fast successful phase diagnostic = %q, want none", output.String())
	}
	now = base.Add(1500 * time.Millisecond)
	diagnostics.observe(context.Background(), "acquire", base, nil)
	diagnostics.observe(context.Background(), "release_reconcile", now, errors.Join(session.ErrFenceConflict, errors.New("secret detail")))

	got := output.String()
	for _, want := range []string{
		`"component":"session_fence"`,
		`"phase":"acquire"`,
		`"elapsed_ms":1500`,
		`"outcome":"slow"`,
		`"phase":"release_reconcile"`,
		`"outcome":"fence_conflict"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("diagnostics = %q, want %s", got, want)
		}
	}
	if strings.Contains(got, "secret detail") {
		t.Fatalf("diagnostics leaked error text: %q", got)
	}
}

func TestFenceDiagnosticsSeparateLongProducerFromRelease(t *testing.T) {
	for _, phase := range []string{"wait_producer", "release_reconcile"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				store := inmemory.NewStore(inmemory.Config{})
				active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "test", PreferredSessionID: "PRIVATE_SESSION"})
				if err != nil {
					t.Fatal(err)
				}
				runner := newFenceTestRunner("PRIVATE_RUN")
				inner := singleEventRuntime{runner: runner}
				fences := &transientReleaseFenceService{SessionFenceService: store, reader: store}
				if phase == "wait_producer" {
					inner.runner = deadlineRunner{runner}
				} else {
					fences.failBeforeCommit = true
				}
				var logs bytes.Buffer
				runtime, err := NewFencedRuntime(FencedRuntimeConfig{
					Runtime: inner, Fences: fences, OwnerID: "PRIVATE_HOST",
					Diagnostics: slog.New(slog.NewJSONHandler(&logs, nil)),
				})
				if err != nil {
					t.Fatal(err)
				}
				req := agent.RunRequest{SessionRef: active.SessionRef, TurnID: "PRIVATE_TURN", Input: "PRIVATE_INPUT"}
				run, err := runtime.Run(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				time.Sleep(20 * time.Minute)
				if logs.Len() != 0 {
					t.Fatal("live producer reported as stalled")
				}
				runner.finish()
				if err := run.Handle.WaitCompletion(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) != (phase == "wait_producer") {
					t.Fatalf("completion = %v", err)
				}
				// Advance the virtual clock through the existing release retry.
				synctest.Wait()
				if phase == "release_reconcile" {
					time.Sleep(time.Second)
					synctest.Wait()
				}
				if held, err := store.SessionFence(ctx, active.SessionRef); err != nil || held.FenceID != "" {
					t.Fatal("fence still held after completion")
				}
				got := logs.String()
				hash := sha256.Sum256([]byte(req.TurnID))
				t.Logf("fence diagnostics = %s", got)
				if strings.Contains(got, "PRIVATE_") || strings.Count(got, `"phase":`) != 1 || !strings.Contains(got, `"phase":"`+phase+`"`) || !strings.Contains(got, fmt.Sprintf(`"turn_hash":"%x"`, hash[:12])) {
					t.Error("expected only the correlated failing phase")
				}
				if phase == "wait_producer" && (!strings.Contains(got, `"elapsed_ms":1200000`) || !strings.Contains(got, `"outcome":"deadline"`)) {
					t.Error("wait must cover the full producer lifetime")
				}
			})
		})
	}
}

type deadlineRunner struct{ *fenceTestRunner }

func (r deadlineRunner) WaitCompletion(ctx context.Context) error {
	if err := r.fenceTestRunner.WaitCompletion(ctx); err != nil {
		return err
	}
	return fmt.Errorf("PRIVATE_DETAIL: %w", context.DeadlineExceeded)
}
