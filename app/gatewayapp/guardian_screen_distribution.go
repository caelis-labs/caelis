package gatewayapp

import (
	"fmt"
	"math"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Screening supports the four ACP kinds, never guesses from names or IDs, and
// needs both outcomes. Other valid option sets go directly to the Agent.
func guardianScreenOptions(payload *approval.Payload) error {
	fail := func() error {
		return &guardianScreenError{reason: "options_not_screenable", cause: fmt.Errorf("classifier requires canonical allow and reject options (at most 255)")}
	}
	if payload == nil || len(payload.Options) > 255 || approval.ValidateACPOptions(payload.Options) != nil {
		return fail()
	}
	allow, deny := false, false
	for _, option := range payload.Options {
		switch option.Kind {
		case "allow_once", "allow_always":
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
// evidence judgments. Scope is selected separately: prefer once and never
// broaden authority by combining option mass.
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
	if guardianScreenOptions(req.Approval) != nil || len(response.Answers) != 3 || decision.Type != judgment.Choice || len(decision.Probabilities) != len(req.Approval.Options) {
		return approval.Option{}, guardianScreenGate("invalid_decision")
	}
	groups := map[string]float64{"allow": 0, "deny": 0}
	kinds := make([]string, len(req.Approval.Options))
	for index, option := range req.Approval.Options {
		p, ok := decision.Probabilities[option.ID]
		if !ok || !guardianScreenProbability(p) {
			return approval.Option{}, guardianScreenGate("invalid_decision")
		}
		kind := "deny"
		if option.Kind == "allow_once" || option.Kind == "allow_always" {
			kind = "allow"
		}
		kinds[index] = kind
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
	nativeMCP := req.RuntimeRequest.Authorization != nil
	onceIndex, expandedIndex := -1, -1
	for index, option := range req.Approval.Options {
		if kinds[index] != winner {
			continue
		}
		isOnce := option.Kind == "allow_once" || option.Kind == "reject_once"
		persistence, typed := req.RuntimeRequest.Authorization.Choice(option.ID)
		isNativeSession := nativeMCP && typed && persistence != session.AuthorizationOnce
		if isOnce && !isNativeSession {
			if onceIndex < 0 || decision.Probabilities[option.ID] > decision.Probabilities[req.Approval.Options[onceIndex].ID] {
				onceIndex = index
			}
		} else if expandedIndex < 0 || decision.Probabilities[option.ID] > decision.Probabilities[req.Approval.Options[expandedIndex].ID] {
			expandedIndex = index
		}
	}
	// Outcome agreement can support only a genuine once option. A broader
	// scope needs a decisive lead for that exact option, even when ACP carries
	// its native Session scope under allow_once kind.
	// Recover a rounded excess only for a genuine one-time decision.
	if groups[winner] <= 1 && expandedIndex >= 0 && guardianDistributionDominates(decision.Probabilities, req.Approval.Options[expandedIndex].ID, 20, .9) {
		return req.Approval.Options[expandedIndex], nil
	}
	if onceIndex < 0 {
		return approval.Option{}, guardianScreenGate("scope_not_dominant")
	}
	return req.Approval.Options[onceIndex], nil
}

// Compare normalized lead and odds over the runner-up. This uses the whole
// distribution, tolerates decimal rounding, and rejects ties, missing data and
// malformed probabilities. These are abstention rules, not calibrated
// correctness or authorization probabilities.
func guardianDistributionDominates(values map[string]float64, selected string, ratio, gap float64) bool {
	p, ok := values[selected]
	if !ok || len(values) < 2 {
		return false
	}
	total, runner := 0.0, 0.0
	for key, value := range values {
		if !guardianScreenProbability(value) {
			return false
		}
		total += value
		if key != selected && value > runner {
			runner = value
		}
	}
	return guardianLeadGate(p, runner, total, ratio, gap) == ""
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
