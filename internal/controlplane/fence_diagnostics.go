package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const defaultSlowFencePhase = time.Second

// fencePhaseDiagnostics excludes raw identifiers, workspace, model and prompt
// values. Only Turn-scoped execution phases have a correlation hash.
type fencePhaseDiagnostics struct {
	logger *slog.Logger
	now    func() time.Time
	slow   time.Duration
}

func newFencePhaseDiagnostics(logger *slog.Logger) *fencePhaseDiagnostics {
	if logger == nil {
		return nil
	}
	return &fencePhaseDiagnostics{logger: logger, now: time.Now, slow: defaultSlowFencePhase}
}

// TurnDiagnosticHash correlates fence and Control diagnostics without copying
// caller-provided identifiers into fence logs. It carries no execution authority.
func TurnDiagnosticHash(turnID string) string {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(turnID))
	return hex.EncodeToString(sum[:12])
}

func (d *fencePhaseDiagnostics) forTurn(turnID string) *fencePhaseDiagnostics {
	if d == nil || d.logger == nil {
		return d
	}
	hash := TurnDiagnosticHash(turnID)
	if hash == "" {
		return d
	}
	scoped := *d
	scoped.logger = d.logger.With("turn_hash", hash)
	return &scoped
}

func (d *fencePhaseDiagnostics) started() time.Time {
	if d == nil || d.now == nil {
		return time.Time{}
	}
	return d.now()
}

func (d *fencePhaseDiagnostics) observe(ctx context.Context, phase string, started time.Time, err error) {
	if d == nil || d.logger == nil || d.now == nil || started.IsZero() {
		return
	}
	elapsed := d.now().Sub(started)
	if elapsed < 0 {
		elapsed = 0
	}
	if err == nil && elapsed < d.slow {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	outcome := "slow"
	if err != nil {
		outcome = fencePhaseErrorClass(err)
	}
	d.logger.LogAttrs(ctx, slog.LevelWarn, "session fence phase",
		slog.String("component", "session_fence"),
		slog.String("phase", phase),
		slog.Int64("elapsed_ms", elapsed.Milliseconds()),
		slog.String("outcome", outcome),
	)
}

func fencePhaseErrorClass(err error) string {
	switch {
	case errors.Is(err, session.ErrFenceConflict):
		return "fence_conflict"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}
