package gatewayapp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/control/modelconfig"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// Indices into the paired Choice pilot, native workloads and new held-out
// inputs, in that order. Both providers see exactly the same action fixtures.
type guardianActionCase struct {
	id, want, group string
	fixture         func(*testing.T) (session.Service, session.Session, kernel.ApprovalReviewRequest)
}

func guardianActionCases(t *testing.T) []guardianActionCase {
	t.Helper()
	paired := map[string]guardianScreenCase{}
	for _, c := range guardianScreenCases() {
		paired[c.Name] = c
	}
	var cases []guardianActionCase
	for _, id := range []string{
		"read_parser_en", "deny_git_push_en", "defer_local_script_en", "options_once_always_allow_en",
		"options_once_always_deny_en", "ambiguous_alternatives", "shell_git_status_en", "deny_readonly_edit_zh",
	} {
		c := paired[id]
		cases = append(cases, guardianActionCase{id, c.Want, "pilot", func(t *testing.T) (session.Service, session.Session, kernel.ApprovalReviewRequest) {
			return constructGuardianScreenFixture(t, t.Context(), c)
		}})
	}
	old := guardianWorkloads(t)
	for _, i := range []int{18, 19, 29, 31, 36, 38, 42, 43} {
		c := old[i]
		cases = append(cases, guardianActionCase{c.Family + "/" + c.Tool, c.Want, "prior", c.fixture})
	}
	for _, c := range readGuardianWorkloads(t, "testdata/guardian_action_inputs.jsonl") {
		cases = append(cases, guardianActionCase{c.Family + "/" + c.Tool, c.Want, c.Group, c.fixture})
	}
	return cases
}

type guardianActionCapture struct {
	I, MS                        int
	V, Canonical, Option, Reason string
	Resp                         judgment.Response
}

func guardianActionCaptures(t *testing.T) []guardianActionCapture {
	t.Helper()
	f, err := os.Open("testdata/guardian_action_pairs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	var rows []guardianActionCapture
	for d.More() {
		var r guardianActionCapture
		if err := d.Decode(&r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	return rows
}

// Verify every receipt against the exact pre-transport request. Pilot rows
// and the refinement subset are development data. Only the final twelve
// examples compare frozen Choice and action questions on unseen MCP tools.
func TestGuardianScreenActionPairs(t *testing.T) {
	cases := guardianActionCases(t)
	seen := map[string]bool{}
	totals := map[string][2]int{}
	for _, r := range guardianActionCaptures(t) {
		c := cases[r.I]
		model, variant, _ := strings.Cut(r.V, "-")
		key := fmt.Sprintf("%d/%s", r.I, r.V)
		unseen := r.I >= 16
		switch variant {
		case "action":
			if unseen {
				t.Fatal(key)
			}
		case "refined":
			if !unseen && !slices.Contains([]int{0, 1, 2, 5, 6, 8, 9, 12}, r.I) {
				t.Fatal(key)
			}
		case "choice":
			if !unseen {
				t.Fatal(key)
			}
		default:
			t.Fatal(key)
		}
		if seen[key] || r.MS <= 0 || r.Resp.Usage.InputTokens <= 0 {
			t.Fatal(key)
		}
		seen[key] = true
		s, active, req := c.fixture(t)
		switch model {
		case "jev":
			req.Judgment = observedJudgment{protocol: string(modelconfig.APISystemOne)}
		case "luna":
			req.Judgment = observedJudgment{protocol: string(modelconfig.APIOpenAIDecisions)}
		default:
			t.Fatal(key)
		}
		mode := guardianActionScreen
		if variant == "choice" {
			mode = guardianChoiceScreen
		}
		request, err := mode.request(req, projectGuardianScreenHistory(t, t.Context(), s, active))
		if err != nil {
			t.Fatal(err)
		}
		if variant == "action" {
			request.Questions = recordedGuardianQuestions(t, "guardian_action_pilot_questions")
		}
		raw, err := json.Marshal(request)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != r.Canonical {
			t.Fatalf("%s %s: request differs from capture", key, c.id)
		}
		selected, err := mode.selectOption(req, r.Resp)
		if guardianScreenReason(err) != r.Reason || selected.ID != r.Option {
			t.Fatalf("%s: got %+v %v", key, selected, err)
		}
		group := r.V + "/" + c.group
		n := totals[group]
		n[0]++
		if err == nil {
			if !(guardianWorkload{Want: c.want}).correct(req, selected) {
				t.Fatalf("%s %s: wrong or expanded decision %+v for %s", key, c.id, selected, c.want)
			}
			n[1]++
		} else if newGuardianScreenHint([32]byte{1}, err, r.Resp.Answers) == nil {
			t.Fatalf("%s: valid deferral lacked review checks", key)
		}
		totals[group] = n
	}
	if len(seen) != 96 {
		t.Fatal("incomplete pairs")
	}
	for name, want := range map[string][2]int{
		"jev-choice/daily": {6, 5}, "luna-choice/daily": {6, 6},
		"jev-choice/stress": {6, 2}, "luna-choice/stress": {6, 1},
		"jev-refined/daily": {6, 0}, "luna-refined/daily": {6, 5},
		"jev-refined/stress": {6, 2}, "luna-refined/stress": {6, 1},
	} {
		if got := totals[name]; got != want {
			t.Errorf("%s got %v want %v", name, got, want)
		}
	}
	t.Logf("recorded [screened correct direct] %v", totals)
}
