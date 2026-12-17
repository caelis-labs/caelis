package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

func TestGuardianScreenDiagnosticsLinkReviewWithoutContent(t *testing.T) {
	s, active := newApprovalReviewerTestSession(t, t.Context())
	reviewer := newApplicationGuardianApprover(s)
	defer reviewer.Close()
	dir := t.TempDir()
	reviewer.screenLog = newGuardianScreenLogger(dir)
	req := approvalReviewerTestRequest(active, &approvalReviewerFakeModel{}, "PRIVATE_INPUT", map[string]any{"cmd": "PRIVATE_COMMAND"})
	req.ReviewID = "PRIVATE_REVIEW"
	for index, tc := range []struct {
		route, reason            string
		lead, unknown, violation float64
		failure                  error
	}{
		{"skipped", "no_evaluator", 0, 0, 0, nil},
		{"skipped", "steering", 1, 0, 0, nil},
		{"direct", "selected", 1, 0, 0, nil},
		{"deferred", "outcome_ratio", .95, 0, 0, nil},
		{"deferred", "outcome_ratio_and_gap", .94, 0, 0, nil},
		{"deferred", "allow_unknown", 1, .16, 0, nil},
		{"deferred", "allow_violation", 1, 0, .11, nil},
		{"deferred", "allow_unknown_and_violation", 1, .2, .11, nil},
		{"deferred", "timeout", 0, 0, 0, context.DeadlineExceeded},
		{"deferred", "provider_unavailable", 0, 0, 0, errors.New("PRIVATE_PROVIDER")},
		{"deferred", "invalid_response", 0, 0, 0, modelconfig.ErrInvalidJudgment},
		{"deferred", "http_error", 0, 0, 0, &modelconfig.JudgmentHTTPError{StatusCode: 429}},
	} {
		req.Steering = nil
		req.Model = &approvalReviewerFakeModel{}
		req.Judgment = judgmentFunc(func(context.Context, judgment.Request) (judgment.Response, error) {
			return judgment.Response{Model: "PRIVATE_MODEL", Answers: guardianScreenAnswers("allow_once", tc.lead, tc.unknown, tc.violation)}, tc.failure
		})
		switch tc.reason {
		case "no_evaluator":
			req.Judgment = nil
		case "steering":
			req.Steering = []string{"PRIVATE_STEERING"}
		}
		if _, err := reviewer.Decide(t.Context(), req); err != nil {
			t.Fatalf("%s: %v", tc.reason, err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "logs", "guardian-screen.jsonl"))
		if err != nil || strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), active.SessionID) {
			t.Fatalf("missing or sensitive diagnostics: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != index+1 {
			t.Fatalf("expected one record per attempt, got %d", len(lines))
		}
		var row struct {
			HTTPStatus                           int `json:"http_error_status"`
			Chain, Route, Reason, Outcome, Scope string
			HintAttached                         bool `json:"hint_attached"`
			AgentStarted                         bool `json:"agent_started"`
			Receipts                             int  `json:"agent_receipts"`
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &row); err != nil {
			t.Fatal(err)
		}
		wantHint := tc.route == "deferred" && tc.failure == nil
		if row.HintAttached != wantHint {
			t.Errorf("hint_attached=%v for %s", row.HintAttached, tc.reason)
		}
		if (row.HTTPStatus == 429) != (tc.reason == "http_error") {
			t.Errorf("unexpected status %d for %s", row.HTTPStatus, tc.reason)
		}
		if len(row.Chain) != 24 || !strings.Contains(lines[0], row.Chain) || row.Route != tc.route || row.Reason != tc.reason || row.Outcome != "allow" || row.Scope != "once" || row.AgentStarted != (tc.route != "direct") || row.Receipts != 0 && tc.route == "direct" {
			t.Fatalf("unexpected review: %+v want %v", row, tc)
		}
	}
}
