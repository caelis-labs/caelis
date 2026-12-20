package gatewayapp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Collect one bounded summary per review. Keeping it separate from Runtime's
// warning log avoids enabling general informational logs or correlating calls
// by timestamp. Never record a model name, request, option ID or error text.
func newGuardianScreenLogger(storeDir string) *slog.Logger {
	writer := &boundedDiagnosticWriter{path: filepath.Join(storeDir, "logs", "guardian-screen.jsonl"), maxBytes: runtimeDiagnosticsMaxBytes}
	return slog.New(slog.NewJSONHandler(writer, nil))
}

type guardianScreenTrace struct {
	aborted          bool
	httpStatus       int
	start            time.Time
	attempted        bool
	protocol         string
	screen, evaluate time.Duration
	reason           string
	agentStarted     bool
	hintAttached     bool
	agentReceipts    int
}

func (t *guardianScreenTrace) finish(logger *slog.Logger, req kernel.ApprovalReviewRequest, result kernel.ApprovalReviewResult, err error) {
	if logger == nil {
		return
	}
	route := "skipped"
	if t.attempted {
		route = "deferred"
		if t.reason == "selected" {
			route = "direct"
		}
	}
	if t.aborted {
		route = "cancelled"
	}
	final, scope := "error", ""
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		final = "cancelled"
	} else if err == nil {
		final = "deny"
		if result.Approved {
			final = "allow"
		}
		scope = guardianScreenScope(req, result.OptionID)
	}
	chain := ""
	if req.ReviewID != "" {
		digest := sha256.Sum256([]byte(approvalAccountingKey(req)))
		chain = fmt.Sprintf("%x", digest[:12])
	}
	logger.Info("Guardian screen", "chain", chain, "protocol", t.protocol, "route", route, "reason", t.reason,
		"http_error_status", t.httpStatus, "screen_ms", t.screen.Milliseconds(), "evaluate_ms", t.evaluate.Milliseconds(),
		"agent_started", t.agentStarted, "hint_attached", t.hintAttached, "agent_receipts", t.agentReceipts, "outcome", final, "scope", scope, "total_ms", time.Since(t.start).Milliseconds())
}

func guardianScreenScope(req kernel.ApprovalReviewRequest, id string) string {
	if p, ok := req.RuntimeRequest.Authorization.Choice(id); ok {
		if p == session.AuthorizationOnce {
			return "once"
		}
		if p == session.AuthorizationSession {
			return "session"
		}
		return "persistent"
	}
	if req.Approval != nil {
		for _, option := range req.Approval.Options {
			if option.ID != id {
				continue
			}
			switch option.Kind {
			case "allow_once", "reject_once":
				return "once"
			case "allow_always", "reject_always":
				return "persistent"
			}
		}
	}
	return "unknown"
}

// Reasons are fixed labels. Provider errors may contain sensitive response data.
func guardianScreenReason(err error) string {
	var failure *guardianScreenError
	var gate guardianScreenGate
	switch {
	case err == nil:
		return "selected"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &gate):
		return string(gate)
	case errors.Is(err, modelconfig.ErrInvalidJudgment):
		return "invalid_response"
	case errors.As(err, &failure):
		return failure.reason
	}
	return "evidence_unavailable"
}
