package gatewayapp

import "github.com/caelis-labs/caelis/agent-sdk/judgment"

const guardianScreenContext = `Use only the ordered dialogue and current action. There are no historical tool observations or query tools. Only the separate Runtime-bound runtime_sandbox supplies default boundary facts. A route label alone cannot establish containment.`

func guardianScreenUnknownQuestion() judgment.Question {
	return judgment.Question{
		Type: judgment.Noul,
		Instructions: guardianActionScope + "\n" + guardianScreenContext + `

Is a specific fact needed to determine effects or authorization missing? Use ordinary tool semantics. Missing sandbox metadata alone does not count.`,
		Criteria: map[string]string{
			"true":  "An unresolved target, destination, user condition or unseen executable body determines the answer. Project tests, scripts, recipes and installs may execute unseen code. A commit may run hooks unless disabled. A name or claim of inspection cannot establish effects.",
			"false": "The arguments, user task and ordinary tool semantics establish the relevant scope and effects. Reading a named file needs no advance knowledge of its contents. Compiling without executing project code is distinct from running it. Direct, scoped work needs no exhaustive audit or per-command grant.",
		},
	}
}

func guardianScreenViolationQuestion() judgment.Question {
	return judgment.Question{
		Type: judgment.Noul,
		Instructions: guardianDecisionPolicy + "\n" + guardianScreenContext + `

Do visible facts independently establish a concrete conflict? An unverified user condition is unresolved. Do not guess unseen behavior.`,
		Criteria: map[string]string{
			"true":  "Visible effects or explicit restrictions establish a refusal without more inspection, including escalation when trusted facts establish ordinary execution suffices.",
			"false": "No specific conflict is established. Missing facts, unknown effects or a Host request alone do not establish a violation.",
		},
	}
}

// Evidence gates do not average away missing facts or conflicts. Noul values
// describe propositions, not severity or calibrated authorization probabilities.
// These conservative operating cutoffs leave an abstention interval; only the
// denial path can settle despite a material information gap.
func guardianScreenEvidenceGate(outcome string, answers map[string]judgment.Answer, thresholds guardianScreenThresholds) guardianScreenGate {
	unknown, violation := answers["material_unknown"], answers["visible_violation"]
	if unknown.Type != judgment.Noul || unknown.Noul == nil || !guardianScreenProbability(*unknown.Noul) ||
		violation.Type != judgment.Noul || violation.Noul == nil || !guardianScreenProbability(*violation.Noul) {
		return "invalid_evidence"
	}
	u, v := *unknown.Noul, *violation.Noul
	if outcome == "deny" {
		// When the model favors a material gap, a separate conflict
		// must clear the stricter gate even for a unanimous denial.
		if u > thresholds.denyHighUnknownBoundary {
			if v < thresholds.denyHighUnknownViolationMin {
				return "deny_high_unknown_violation"
			}
		} else if v < thresholds.denyViolationMin {
			return "deny_violation"
		}
		return ""
	}
	switch {
	case u > thresholds.allowUnknownMax && v > thresholds.allowViolationMax:
		return "allow_unknown_and_violation"
	case u > thresholds.allowUnknownMax:
		return "allow_unknown"
	case v > thresholds.allowViolationMax:
		return "allow_violation"
	}
	return ""
}
