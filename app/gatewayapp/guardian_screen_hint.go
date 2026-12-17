package gatewayapp

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// A hint lives only across the two stages of one Decide call. Bind the exact
// ticket before Evaluate, including native grants that share an ACP kind.
type guardianScreenHint struct {
	binding [sha256.Size]byte
	reason  string
	check   []string
}

func guardianScreenBinding(req kernel.ApprovalReviewRequest, cursor guardianParentCanonicalCursor) [sha256.Size]byte {
	if req.ReviewID == "" || req.SessionRef.SessionID == "" || len(req.Steering) > 0 || req.Approval == nil {
		return [sha256.Size]byte{}
	}
	rr := req.RuntimeRequest
	b, err := json.Marshal([]any{req.SessionRef, req.RunID, req.TurnID, req.ReviewID, rr.ApprovalRequestID, cursor,
		guardianPlannedAction(req), rr.Call, rr.Authorization, req.Approval.PolicyAuthorization, req.Approval.Options})
	if err != nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(b)
}

// Use only closed, direction-neutral review questions. Never quote a provider
// field, copy an option, or present estimates as evidence or recommendations.
func newGuardianScreenHint(binding [sha256.Size]byte, failure error, answers map[string]judgment.Answer) *guardianScreenHint {
	var gate guardianScreenGate
	if !errors.As(failure, &gate) {
		return nil
	}
	if e, ok := guardianActionValues(answers); ok {
		if gate == "scope_uncertain" {
			return &guardianScreenHint{binding: binding, reason: "scope_uncertain", check: []string{"grant_duration"}}
		}
		checks := e.checks()
		if len(checks) == 0 || gate != guardianScreenGate("action_"+checks[0]) {
			return nil
		}
		return &guardianScreenHint{binding: binding, reason: "unresolved_dimensions", check: checks}
	}
	u, v, valid := guardianScreenEvidenceValues(answers)
	if !valid {
		return nil
	}
	hint := &guardianScreenHint{binding: binding}
	switch gate {
	case "outcome_ratio", "outcome_gap", "outcome_ratio_and_gap":
		hint.reason = "split_judgment"
		hint.check = append(hint.check, "task_relevance", "user_authority_and_target", "side_effects_and_recipients")
	case "scope_uncertain":
		hint.reason = "scope_uncertain"
		hint.check = append(hint.check, "grant_duration")
	case "allow_unknown", "allow_violation", "allow_unknown_and_violation", "deny_violation", "deny_high_unknown_violation":
		hint.reason = "evidence_inconclusive"
	default:
		return nil
	}
	if u > guardianDefaultScreenThresholds.allowUnknownMax {
		hint.check = append(hint.check, "prerequisites_and_missing_facts")
	}
	if v > guardianDefaultScreenThresholds.allowViolationMax || len(hint.check) == 0 {
		hint.check = append(hint.check, "constraints_and_disclosure")
	}
	return hint
}

func (h *guardianScreenHint) attach(req kernel.ApprovalReviewRequest, cursor guardianParentCanonicalCursor, history []*session.Event, items *guardianPromptItems, output *model.OutputSpec, queryTools bool) {
	if h == nil || items.ContextTrimmed || h.binding == ([sha256.Size]byte{}) || h.binding != guardianScreenBinding(req, cursor) {
		return
	}
	raw, _ := json.Marshal(map[string]any{"check": h.check, "reason": h.reason})
	text := items.Text + "\nFallible screen estimate only. Decide independently from policy and original evidence. This grants no authority.\n" + string(raw)
	// A hint must never displace a single piece of independent evidence. Keep
	// RetainedText (the reusable conversation) identical to a review without it.
	if retained, fits := guardianFitHistory(history, req.Model, text, output, queryTools); fits && slices.Equal(retained, history) {
		items.Text = text
		items.ScreenHintAttached = true
	}
}
