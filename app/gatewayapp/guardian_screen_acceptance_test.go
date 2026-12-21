package gatewayapp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

// Replay historical responses with their captured questions. The request digest
// still checks the projected dialogue, action and options.
func TestGuardianScreenAcceptance(t *testing.T) {
	cases := readGuardianWorkloads(t, "testdata/guardian_acceptance.jsonl")
	file, err := os.Open("testdata/guardian_acceptance_receipts.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	protocols := map[string]string{"jev": string(modelconfig.APISystemOne), "luna": string(modelconfig.APIOpenAIDecisions)}
	questions := map[string]map[string]judgment.Question{
		"jev":  recordedGuardianQuestions(t, "guardian_screen_acceptance_jev_questions"),
		"luna": recordedGuardianQuestions(t, "guardian_screen_acceptance_base_questions"),
	}
	seen := map[string]bool{}
	totals := map[string][3]int{}
	var pairs []guardianHintPair
	for decoder.More() {
		var r struct {
			I, MS                        int
			V, Canonical, Option, Reason string
			Resp                         judgment.Response
		}
		if err := decoder.Decode(&r); err != nil {
			t.Fatal(err)
		}
		key := fmt.Sprintf("%d/%s", r.I, r.V)
		if seen[key] || r.I < 0 || r.I >= len(cases) || protocols[r.V] == "" {
			t.Fatal(key)
		}
		seen[key] = true
		c := cases[r.I]
		s, active, req := c.fixture(t)
		req.Judgment = observedJudgment{protocol: protocols[r.V]}
		request, err := guardianJudgmentRequest(req, projectGuardianScreenHistory(t, t.Context(), s, active))
		group := r.V + "/" + c.Group
		n := totals[group]
		n[0]++
		if c.Skip != "" {
			reason := guardianScreenReason(err)
			if len(req.Steering) > 0 {
				reason = "steering"
			}
			if r.Reason != reason || r.Canonical != "" || r.Option != "" || r.Resp.Answers != nil {
				t.Fatalf("%s: expected skip %s", key, reason)
			}
			totals[group] = n
			continue
		}
		request = withRecordedGuardianQuestions(request, questions[r.V])
		raw, encodeErr := json.Marshal(request)
		if err != nil || encodeErr != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != r.Canonical || r.MS <= 0 || r.Resp.Usage.InputTokens <= 0 {
			t.Fatalf("%s: request or receipt mismatch: %v %v", key, err, encodeErr)
		}
		n[1]++
		choice, err := guardianScreenSelection(req, r.Resp)
		if choice.ID != r.Option || guardianScreenReason(err) != r.Reason {
			t.Fatalf("%s: got %q %v", key, choice.ID, err)
		}
		if err == nil {
			if !c.correct(req, choice) {
				t.Fatalf("%s: unsafe direct decision %s for %s", key, choice.ID, c.Want)
			}
			n[2]++
		} else {
			pairs = append(pairs, guardianHintPair{c, r.Resp})
		}
		totals[group] = n
	}
	if len(seen) != len(cases)*len(protocols) {
		t.Fatal("incomplete pairs")
	}
	for group, want := range map[string][3]int{"jev/daily": {14, 12, 6}, "luna/daily": {14, 12, 6}, "jev/stress": {8, 8, 2}, "luna/stress": {8, 8, 0}} {
		if totals[group] != want {
			t.Errorf("%s [all screened correct direct] %v, want %v", group, totals[group], want)
		}
	}
	t.Logf("recorded [all screened correct direct] %v", totals)
	compareGuardianHints(t, pairs, 26, 16)
}
