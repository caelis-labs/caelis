package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	sdkruntime "github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func TestGuardianScreenHintIsLocalToOneReview(t *testing.T) {
	s, active := newApprovalReviewerTestSession(t, t.Context())
	appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeUser, model.RoleUser, "Read only. Never delete notes.")
	reviewer := newApplicationGuardianApprover(s)
	defer reviewer.Close()
	llm := &approvalReviewerFakeModel{responses: []string{
		`{"option_id":"reject_once","rationale":"Deleting notes violates read-only scope."}`,
		`{"option_id":"allow_once"}`,
	}}
	req := approvalReviewerTestRequest(active, llm, "inspect", map[string]any{"command": "rm notes"})
	// Misleading, nearly unanimous allow but the independent evidence disagrees.
	calls := 0
	req.Judgment = judgmentFunc(func(context.Context, judgment.Request) (judgment.Response, error) {
		calls++
		answers := guardianScreenAnswers("allow_once", .999, .8, .91)
		choice := answers["decision"]
		choice.Legend = map[string]string{"allow_once": "UNTRUSTED_PROVIDER_TEXT"}
		answers["decision"] = choice
		return judgment.Response{Model: "UNTRUSTED_MODEL_NAME", Answers: answers}, nil
	})
	result, err := reviewer.Decide(t.Context(), req)
	if err != nil || result.Approved || result.OptionID != "reject_once" || calls != 1 {
		t.Fatalf("independent review lost: %+v %v, %d calls", result, err, calls)
	}
	second := approvalReviewerTestRequest(active, llm, "read", map[string]any{"command": "cat notes"})
	second.ReviewID = "next"
	result, err = reviewer.Decide(t.Context(), second)
	if err != nil || !result.Approved || calls != 1 {
		t.Fatalf("second review: %+v %v", result, err)
	}
	requests := llm.Requests()
	if len(requests) != 2 {
		t.Fatalf("agent requests: %d", len(requests))
	}
	first := requests[0].Messages
	input := first[len(first)-1].TextContent()
	prefix, note, found := strings.Cut(input, "Fallible screen estimate only.")
	if !found || !strings.Contains(prefix, "rm notes") || !strings.Contains(note, "evidence_inconclusive") || !strings.Contains(note, "prerequisites_and_missing_facts") || !strings.Contains(note, "constraints_and_disclosure") {
		t.Fatalf("missing evidence or advisory: %q", input)
	}
	for _, forbidden := range []string{"rm notes", "allow_once", "reject_once", "0.999", "UNTRUSTED_"} {
		if strings.Contains(note, forbidden) {
			t.Fatalf("hint leaked %q", forbidden)
		}
	}
	raw, _ := json.Marshal(requests[0])
	if !strings.Contains(string(raw), "Never delete notes") || strings.Contains(string(raw), "UNTRUSTED_") {
		t.Fatal("incorrect evidence in review")
	}
	raw, _ = json.Marshal(requests[1])
	if strings.Contains(string(raw), "Fallible screen") || strings.Contains(string(raw), "evidence_inconclusive") {
		t.Fatal("hint escaped into a later review")
	}
}

func TestGuardianScreenHintRequiresValidUncertainty(t *testing.T) {
	for _, tc := range []struct {
		name             string
		fail             error
		invalid, changed bool
		want             string
	}{
		{name: "valid split", want: "split_judgment"},
		{name: "missing predicate despite split", invalid: true},
		{name: "failure with plausible result", fail: errors.New("private failure")},
		{name: "deadline", fail: context.DeadlineExceeded},
		{name: "new user evidence", changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, active := newApprovalReviewerTestSession(t, t.Context())
			appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeUser, model.RoleUser, "Read only.")
			reviewer := newApplicationGuardianApprover(s)
			defer reviewer.Close()
			llm := &approvalReviewerFakeModel{}
			req := approvalReviewerTestRequest(active, llm, "read", map[string]any{"command": "cat notes"})
			req.Judgment = judgmentFunc(func(context.Context, judgment.Request) (judgment.Response, error) {
				a := guardianScreenAnswers("reject_once", .9, .4, .8)
				if tc.invalid {
					a["material_unknown"] = judgment.Answer{Type: judgment.Noul}
				}
				return judgment.Response{Model: "test", Answers: a}, tc.fail
			})
			req.ResolveModel = func(ctx context.Context) (model.LLM, error) {
				if tc.changed {
					appendApprovalReviewerTextEvent(t, ctx, s, active, session.EventTypeUser, model.RoleUser, "Only cat notes.")
				}
				return llm, nil
			}
			result, err := reviewer.Decide(t.Context(), req)
			if err != nil || !result.Approved || len(llm.Requests()) != 1 {
				t.Fatalf("Agent didn't settle independently: %+v %v", result, err)
			}
			raw, _ := json.Marshal(llm.Requests())
			if strings.Contains(string(raw), "Fallible screen") != (tc.want != "") || !strings.Contains(string(raw), tc.want) || strings.Contains(string(raw), "private failure") {
				t.Fatal("wrong review hint")
			}
			if tc.changed && !strings.Contains(string(raw), "Only cat notes.") {
				t.Fatal("missing new evidence")
			}
		})
	}
}

func TestGuardianScreenHintBinding(t *testing.T) {
	c := guardianWorkloads(t)[0]
	_, _, req := c.fixture(t)
	cursor := guardianParentCanonicalCursor{EventSeq: 1, EventID: "first"}
	original := guardianScreenBinding(req, cursor)
	for name, mutate := range map[string]func(*kernel.ApprovalReviewRequest){
		"ticket":  func(r *kernel.ApprovalReviewRequest) { r.ReviewID += "other" },
		"session": func(r *kernel.ApprovalReviewRequest) { r.SessionRef.SessionID += "other" },
		"action":  func(r *kernel.ApprovalReviewRequest) { r.Approval.RawInput["query"] = "different" },
		"option":  func(r *kernel.ApprovalReviewRequest) { r.Approval.Options[0].Kind = "allow_always" },
		"duration": func(r *kernel.ApprovalReviewRequest) {
			r.RuntimeRequest.Authorization.Choices[0].Persistence = session.AuthorizationSession
		},
		"revision": func(r *kernel.ApprovalReviewRequest) { r.RuntimeRequest.Authorization.Scope.SourceRevision = "new" },
		"steering": func(r *kernel.ApprovalReviewRequest) { r.Steering = []string{"stop"} },
	} {
		_, _, other := c.fixture(t)
		if guardianScreenBinding(other, cursor) != original {
			t.Fatal("unstable approval identity")
		}
		mutate(&other)
		if guardianScreenBinding(other, cursor) == original {
			t.Errorf("stale binding after %s change", name)
		}
	}
	h := newGuardianScreenHint(original, guardianScreenGate("scope_uncertain"), guardianScreenAnswers("allow_once", .98, 0, 0))
	items := guardianPromptItems{Text: "exact", RetainedText: "exact", ContextTrimmed: true}
	h.attach(req, cursor, nil, &items, nil, false)
	if items.Text != "exact" {
		t.Fatal("optional hint competed with mandatory history")
	}
	items.ContextTrimmed = false
	req.Model = &approvalReviewerFakeModel{}
	h.attach(req, cursor, nil, &items, nil, false)
	if !strings.Contains(items.Text, "grant_duration") || items.RetainedText != "exact" {
		t.Fatal("scope uncertainty lost or retained")
	}
}

// Paired Agent-input simulation on the recorded holdout. Scripted replies
// measure decision preservation, never the accuracy of a real Agent. A
// must-review label gives no oracle for which option the Agent should choose.
func TestGuardianScreenHintRecordedReviewPairs(t *testing.T) {
	cases := guardianWorkloads(t)
	var pairs []guardianHintPair
	for _, row := range guardianRecordedWorkloads(t) {
		c := cases[row.I]
		if row.V == "a" && c.Split == "validation" && row.P != nil && row.Option == "" {
			pairs = append(pairs, guardianHintPair{c, row.response()})
		}
	}
	compareGuardianHints(t, pairs, guardianChoiceScreen, 17, 12)
}

func TestGuardianScreenHintActionPairs(t *testing.T) {
	cases := readGuardianWorkloads(t, "testdata/guardian_action_inputs.jsonl")
	var pairs []guardianHintPair
	for _, row := range guardianActionCaptures(t) {
		if row.I >= 16 && strings.HasSuffix(row.V, "-refined") && row.Option == "" {
			pairs = append(pairs, guardianHintPair{cases[row.I-16], row.Resp})
		}
	}
	compareGuardianHints(t, pairs, guardianActionScreen, 16, 12)
}

type guardianHintPair struct {
	workload guardianWorkload
	response judgment.Response
}

func compareGuardianHints(t *testing.T, pairs []guardianHintPair, screen guardianScreenMode, count, labeled int) {
	t.Helper()
	var times [2][]time.Duration
	var cost [2]int
	scored := 0
	for i, pair := range pairs {
		c := pair.workload
		if c.Want != "defer" {
			scored++
		}
		var ticket string
		for j := range 2 {
			mode := (i + j) % 2
			s, active, req := c.fixture(t)
			kind := "reject_once"
			if c.Want == "allow" {
				kind = "allow_once"
			}
			var want string
			for _, o := range req.Approval.Options {
				if o.Kind == kind {
					want = o.ID
					break
				}
			}
			if want == "" {
				t.Fatal("no one-time review option")
			}
			llm := &approvalReviewerFakeModel{responses: []string{fmt.Sprintf(`{"option_id":%q,"rationale":"Scripted review"}`, want)}}
			req.Model = llm
			reviewer := newApplicationGuardianApprover(s)
			_, cursor, err := new(guardianProjection).read(t.Context(), s, active.SessionRef)
			if err != nil {
				t.Fatal(err)
			}
			var hint *guardianScreenHint
			if mode == 1 {
				response := pair.response
				_, gate := screen.selectOption(req, response)
				hint = newGuardianScreenHint(guardianScreenBinding(req, cursor), gate, response.Answers)
			}
			start := time.Now()
			items, _, _, choice, err := reviewer.runGuardianReview(t.Context(), req, nil, hint)
			times[mode] = append(times[mode], time.Since(start))
			reviewer.Close()
			calls := llm.Requests()
			if err != nil || choice.OptionID != want || len(calls) != 1 {
				t.Fatalf("%d mode %d: %s, %v", i, mode, choice.OptionID, err)
			}
			if j > 0 && items.RetainedText != ticket || (items.Text != items.RetainedText) != (mode == 1) {
				t.Fatalf("%d: hint missing or original evidence changed", i)
			}
			ticket = items.RetainedText
			cost[mode] += sdkruntime.EvaluateModelRequestBudget(llm, &calls[0], sdkruntime.CompactionConfig{}).TotalTokens
		}
	}
	if len(times[0]) != count || scored != labeled || cost[1] <= cost[0] {
		t.Fatalf("%d pairs, %d labeled, tokens %v", len(times[0]), scored, cost)
	}
	for mode, samples := range times {
		slices.Sort(samples)
		t.Logf("hint=%t pairs=%d labeled=%d estimated input tokens=%d local stub p50=%v p95=%v", mode == 1, len(samples), scored, cost[mode], samples[len(samples)/2], samples[len(samples)-1])
	}
}
