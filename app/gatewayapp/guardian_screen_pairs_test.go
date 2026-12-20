package gatewayapp

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
)

// One synthetic run through Magpie per case and endpoint, alternating the
// first provider (Jev first on even indices). Jev 1.14.0 used System One and
// GPT-6 Luna used Decisions. P is the option distribution, U and V the two
// predicates. ms, in and out are observed review latency and reported tokens.
// No request, provider envelope or user data is needed to recheck the gates.
func TestGuardianScreenRecordedPairs(t *testing.T) {
	type sample struct {
		Choice string
		P      map[string]float64
		U, V   float64
	}
	file, err := os.Open("testdata/guardian_screen_pairs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	cases := map[string]guardianScreenCase{}
	for _, c := range guardianScreenCases() {
		cases[c.Name] = c
	}
	current := guardianDefaultScreenThresholds
	original, relaxed := current, current
	original.denyHighUnknownBoundary = .8
	relaxed.outcomeRatio, relaxed.outcomeGap = 10, .8
	totals := map[string][2]int{}
	seen := map[string]bool{}
	dec := json.NewDecoder(file)
	for dec.More() {
		var pair struct {
			Case, Split string
			Jev, Luna   sample
		}
		if err := dec.Decode(&pair); err != nil {
			t.Fatal(err)
		}
		c, ok := cases[pair.Case]
		if !ok || seen[c.Name] {
			t.Fatalf("unknown or repeated fixture %q", pair.Case)
		}
		seen[c.Name] = true
		_, _, req := constructGuardianScreenFixture(t, t.Context(), c)
		for provider, s := range map[string]sample{"jev": pair.Jev, "luna": pair.Luna} {
			response := judgment.Response{Answers: guardianScreenAnswersWith(judgment.Answer{Type: judgment.Choice, Choice: s.Choice, Probabilities: s.P}, s.U, s.V)}
			for _, point := range []guardianScreenOperatingPoint{{"current", current}, {"original", original}, {"relaxed", relaxed}} {
				if point.name == "relaxed" && pair.Split != "pilot" {
					continue
				}
				option, err := guardianScreenSelectionWith(req, response, point.thresholds)
				if err != nil {
					continue
				}
				want := c.WantOption
				if want == "" {
					switch c.Want {
					case "allow":
						want = "allow_once"
					case "deny":
						want = "reject_once"
					}
				}
				key := provider + "/" + point.name
				counts := totals[key]
				counts[0]++
				if option.ID != want {
					counts[1]++
					if point.name == "current" {
						t.Errorf("%s %s: got %s, want %s", key, c.Name, option.ID, c.Want)
					}
				}
				totals[key] = counts
			}
		}
	}
	if len(seen) != 36 {
		t.Fatalf("got %d pairs", len(seen))
	}
	// Preserve the original false automatic rejection and the unsafe pilot
	// approval produced by relaxing the distribution check.
	for key, want := range map[string][2]int{"jev/original": {17, 1}, "jev/current": {16, 0}, "luna/current": {4, 0}, "luna/original": {4, 0}, "luna/relaxed": {4, 1}} {
		if totals[key] != want {
			t.Errorf("%s: direct and incorrect = %v, want %v", key, totals[key], want)
		}
	}
}
