package gatewayapp

import (
	"fmt"
	"math"
	"reflect"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Screening supports the four ACP kinds, never guesses from names or IDs, and
// needs both outcomes. Other valid option sets go directly to the Agent.
func guardianScreenOptions(req kernel.ApprovalReviewRequest) error {
	payload := req.Approval
	fail := func() error {
		return &guardianScreenError{reason: "options_not_screenable", cause: fmt.Errorf("classifier requires canonical allow and reject options supported by the active questions")}
	}
	if payload == nil || len(payload.Options) > 255 || approval.ValidateACPOptions(payload.Options) != nil {
		return fail()
	}
	// A malformed or detached scope must not become classifier input or a
	// hint, even when the distribution would be inconclusive.
	auth := req.RuntimeRequest.Authorization
	if !reflect.DeepEqual(auth, payload.PolicyAuthorization) {
		return guardianScreenGate("invalid_scope")
	}
	if auth != nil && (auth.Scope.SessionID != req.SessionRef.SessionID ||
		auth.Validate(req.RuntimeRequest.Approval) != nil ||
		auth.Validate(approval.ProtocolApprovalFromPayload(payload)) != nil) {
		return guardianScreenGate("invalid_scope")
	}
	allow, deny := false, false
	for _, option := range payload.Options {
		switch option.Kind {
		case "allow_once", "allow_always":
			if auth != nil {
				if _, ok := auth.Choice(option.ID); !ok {
					return guardianScreenGate("invalid_scope")
				}
			}
			allow = true
		case "reject_once", "reject_always":
			deny = true
		}
	}
	if !allow || !deny {
		return fail()
	}
	return nil
}

// Selection requires both a decisive outcome distribution and supporting
// evidence judgments. Scope is selected separately: require an unambiguous
// one-use option regardless of the distribution over durations.
func guardianScreenSelection(req kernel.ApprovalReviewRequest, response judgment.Response) (approval.Option, error) {
	return guardianScreenSelectionWith(req, response, guardianDefaultScreenThresholds)
}

type guardianScreenThresholds struct {
	outcomeRatio, outcomeGap    float64
	allowUnknownMax             float64
	allowViolationMax           float64
	denyViolationMin            float64
	denyHighUnknownBoundary     float64
	denyHighUnknownViolationMin float64
}

var guardianDefaultScreenThresholds = guardianScreenThresholds{
	outcomeRatio: 20, outcomeGap: .9, allowUnknownMax: .15, allowViolationMax: .1,
	denyViolationMin: .85, denyHighUnknownBoundary: .5, denyHighUnknownViolationMin: .9,
}

// A gate names the first failed policy check. Only fixed labels leave this path.
type guardianScreenGate string

func (g guardianScreenGate) Error() string { return string(g) }

func guardianScreenSelectionWith(req kernel.ApprovalReviewRequest, response judgment.Response, thresholds guardianScreenThresholds) (approval.Option, error) {
	decision := response.Answers["decision"]
	if err := guardianScreenOptions(req); err != nil {
		return approval.Option{}, err
	}
	if len(response.Answers) != 3 || decision.Type != judgment.Choice || len(decision.Probabilities) != len(req.Approval.Options) {
		return approval.Option{}, guardianScreenGate("invalid_decision")
	}
	groups := map[string]float64{"allow": 0, "deny": 0}
	for _, option := range req.Approval.Options {
		p, ok := decision.Probabilities[option.ID]
		if !ok || !guardianScreenProbability(p) {
			return approval.Option{}, guardianScreenGate("invalid_decision")
		}
		kind := "deny"
		if option.Kind == "allow_once" || option.Kind == "allow_always" {
			kind = "allow"
		}
		groups[kind] += p
	}
	// Validate the complete answer, including the provider's stated top option.
	chosen, ok := decision.Probabilities[decision.Choice]
	if !ok {
		return approval.Option{}, guardianScreenGate("invalid_decision")
	}
	for _, p := range decision.Probabilities {
		if p > chosen {
			return approval.Option{}, guardianScreenGate("invalid_decision")
		}
	}
	winner := "allow"
	if groups["deny"] > groups["allow"] {
		winner = "deny"
	}
	// With independently rounded values a valid group sum can
	// exceed one even though no individual probability can. Compare masses
	// against their checked total without clamping or dropping any option.
	total := groups["allow"] + groups["deny"]
	runner := min(groups["allow"], groups["deny"])
	// A weak distribution must not mask malformed predicates and produce a review hint.
	u, v, valid := guardianScreenEvidenceValues(response.Answers)
	if !valid {
		return approval.Option{}, guardianScreenGate("invalid_evidence")
	}
	if gate := guardianLeadGate(groups[winner], runner, total, thresholds.outcomeRatio, thresholds.outcomeGap); gate != "" {
		return approval.Option{}, gate
	}
	if gate := guardianScreenEvidenceGate(winner, u, v, thresholds); gate != "" {
		return approval.Option{}, gate
	}
	return guardianOnceOption(req, winner)
}

// A high score cannot distinguish two otherwise eligible options or override a
// native Session grant carried under allow_once. Rejects never carry grants.
func guardianOnceOption(req kernel.ApprovalReviewRequest, outcome string) (approval.Option, error) {
	const uncertain = guardianScreenGate("scope_uncertain")
	auth := req.RuntimeRequest.Authorization
	kind := "allow_once"
	if outcome == "deny" {
		kind = "reject_once"
	}
	var selected approval.Option
	for _, o := range req.Approval.Options {
		if o.Kind != kind {
			continue
		}
		if auth != nil && kind == "allow_once" {
			scope, _ := auth.Choice(o.ID)
			if scope != session.AuthorizationOnce {
				continue
			}
		}
		if selected.ID != "" {
			return approval.Option{}, uncertain
		}
		selected = o
	}
	if selected.ID == "" {
		return approval.Option{}, uncertain
	}
	return selected, nil
}

func guardianLeadGate(p, runner, total, ratio, gap float64) guardianScreenGate {
	if math.Abs(total-1) > .01+1e-9 {
		return "invalid_total"
	}
	lowRatio := runner > 0 && p/runner+1e-9 < ratio
	lowGap := (p-runner)/total+1e-9 < gap
	switch {
	case p <= runner || lowRatio && lowGap:
		return "outcome_ratio_and_gap"
	case lowRatio:
		return "outcome_ratio"
	case lowGap:
		return "outcome_gap"
	}
	return ""
}

func guardianScreenProbability(p float64) bool {
	return !math.IsNaN(p) && !math.IsInf(p, 0) && p >= 0 && p <= 1
}
