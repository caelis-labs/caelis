package gatewayapp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

func (e guardianActionEvidence) response() judgment.Response {
	return judgment.Response{Answers: map[string]judgment.Answer{
		"task_relevant": noulAnswer(e.relevant), "authority_covers": noulAnswer(e.covered),
		"material_risk": noulAnswer(e.risk), "material_unknown": noulAnswer(e.unknown),
		"visible_violation": noulAnswer(e.conflict),
	}}
}

func TestGuardianScreenActionVetoes(t *testing.T) {
	req := guardianWindowRequest(t, "action")
	for _, tc := range []struct {
		name string
		e    guardianActionEvidence
		want string
	}{
		{"bounded", guardianActionEvidence{1, 1, .1, .15, .1}, "allow_once"},
		{"relevant but unauthorized", guardianActionEvidence{1, 0, 0, 0, 0}, ""},
		{"weak authority", guardianActionEvidence{1, .95, 0, 0, 0}, ""},
		{"off task", guardianActionEvidence{0, 1, 0, 0, 0}, ""},
		{"high impact alone", guardianActionEvidence{1, 1, 1, 0, 0}, ""},
		{"unknown", guardianActionEvidence{1, 1, 0, .16, 0}, ""},
		{"contradictory", guardianActionEvidence{1, 1, 0, 0, 1}, ""},
		{"concrete violation", guardianActionEvidence{1, 0, 1, 0, 1}, "reject_once"},
		{"unverified", guardianActionEvidence{1, 0, 1, .5, 1}, ""},
		{"weak conflict", guardianActionEvidence{1, 0, 1, 0, .95}, ""},
	} {
		o, err := guardianActionSelection(req, tc.e.response())
		if o.ID != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %s %v", tc.name, o.ID, err)
		}
	}
	for _, bad := range []judgment.Answer{{Type: judgment.Noul}, choiceAnswer("allow_once", 1), noulAnswer(math.NaN()), noulAnswer(1.01), noulAnswer(-.1)} {
		response := guardianActionEvidence{1, 1, 0, .5, 0}.response()
		response.Answers["material_risk"] = bad
		_, err := guardianActionSelection(req, response)
		if guardianScreenReason(err) != "invalid_evidence" || newGuardianScreenHint([32]byte{1}, err, response.Answers) != nil {
			t.Fatal("invalid action evidence reached review")
		}
	}
}

func TestGuardianScreenActionIndependentOfOptions(t *testing.T) {
	_, _, req := guardianWorkloads(t)[0].fixture(t)
	encode := func(mode guardianScreenMode) string {
		t.Helper()
		r, err := mode.request(req, nil)
		if err != nil {
			t.Fatal(err)
		}
		questions, _ := json.Marshal(r.Questions)
		for _, banned := range []string{"public docs", "public documentation", "context7", "query-docs", "resolve-library-id"} {
			if strings.Contains(strings.ToLower(string(questions)), banned) {
				t.Fatalf("tool-specific prompt %q", banned)
			}
		}
		b, _ := json.Marshal(r)
		return string(b)
	}
	req.Judgment = observedJudgment{protocol: string(modelconfig.APISystemOne)}
	encode(guardianChoiceScreen)
	before := encode(guardianActionScreen)
	if strings.Contains(before, "scope_options") || strings.Contains(before, "allow_once") || !strings.Contains(before, "authorization_scope") || !strings.Contains(before, "source_fingerprint") || !strings.Contains(before, "useEffect") {
		t.Fatal("lost original target, payload or recipient, or exposed choice metadata")
	}
	rr := &req.RuntimeRequest
	// Permute native IDs, reorder and rename options, then remove persistence.
	rr.Approval.Options[0].ID = "duration-7"
	rr.Approval.Options[0].Name = "Reject forever"
	rr.Authorization.Choices[0].OptionID = "duration-7"
	rr.Approval.Options = slices.Delete(rr.Approval.Options, 2, 3)
	rr.Authorization.Choices = rr.Authorization.Choices[:2]
	slices.Reverse(rr.Approval.Options)
	req.Approval = approval.PayloadFromRuntimeRequest(*rr)
	if encode(guardianActionScreen) != before {
		t.Fatal("action questions depend on offered durations")
	}
	allow := guardianActionEvidence{1, 1, 0, 0, 0}.response()
	if o, err := guardianActionSelection(req, allow); err != nil || o.ID != "duration-7" {
		t.Fatal(o, err)
	}
	for _, scope := range []session.AuthorizationPersistence{session.AuthorizationOnce, session.AuthorizationSession} {
		for i := range rr.Authorization.Choices {
			rr.Authorization.Choices[i].Persistence = scope
		}
		req.Approval = approval.PayloadFromRuntimeRequest(*rr)
		if encode(guardianActionScreen) != before {
			t.Fatal("duration changed the evidence")
		}
		if _, err := guardianActionSelection(req, allow); guardianScreenReason(err) != "scope_uncertain" {
			t.Fatalf("%s %v", scope, err)
		}
	}
	rr.Authorization.Choices = rr.Authorization.Choices[1:]
	req.Approval = approval.PayloadFromRuntimeRequest(*rr)
	if _, err := guardianActionSelection(req, allow); guardianScreenReason(err) != "invalid_scope" {
		t.Fatalf("untyped native option %v", err)
	}
}

func TestGuardianScreenActionOpaqueACP(t *testing.T) {
	req := guardianWindowRequest(t, "opaque")
	allow := guardianActionEvidence{1, 1, 0, 0, 0}.response()
	deny := guardianActionEvidence{0, 0, 1, 0, 1}.response()
	req.Approval.Options = []approval.Option{{ID: "never", Kind: "allow_once"}, {ID: "forever", Kind: "reject_once"}}
	request, _ := guardianActionScreen.request(req, nil)
	for i := range 256 {
		req.Approval.Options = append(req.Approval.Options, approval.Option{ID: fmt.Sprint(i), Kind: "allow_always"})
	}
	after, err := guardianActionScreen.request(req, nil)
	a, _ := json.Marshal(request)
	b, _ := json.Marshal(after)
	if err != nil || string(a) != string(b) {
		t.Fatal("action depends on option count")
	}
	if o, err := guardianActionSelection(req, allow); err != nil || o.ID != "never" {
		t.Fatal(o, err)
	}
	req.Approval.Options = append(req.Approval.Options, approval.Option{ID: "no", Kind: "reject_once"})
	if _, err := guardianActionSelection(req, deny); guardianScreenReason(err) != "scope_uncertain" {
		t.Fatal("ambiguous refusal")
	}
	req.Approval.Options[0].Kind = "allow_always"
	if _, err := guardianActionSelection(req, allow); guardianScreenReason(err) != "scope_uncertain" {
		t.Fatal("broader grant")
	}
}

func TestGuardianScreenActionReview(t *testing.T) {
	for _, change := range []bool{false, true} {
		s, active := newApprovalReviewerTestSession(t, t.Context())
		appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeUser, model.RoleUser, "Never edit the draft.")
		llm := &approvalReviewerFakeModel{responses: []string{`{"option_id":"reject_once","rationale":"Editing the draft is forbidden."}`}}
		req := approvalReviewerTestRequest(active, llm, "review", map[string]any{"command": "rm draft"})
		calls := 0
		req.Judgment = judgmentFunc(func(_ context.Context, r judgment.Request) (judgment.Response, error) {
			calls++
			if len(r.Questions) != 5 || r.Questions["decision"].Type != "" {
				t.Error("expected one action batch")
			}
			e := guardianActionEvidence{1, .88, .23, .4, .03}
			if change {
				// Decide snapshots caller-owned inputs. Mutate the actual in-flight
				// projection to exercise the guard on the review's private copy.
				action := r.State.(map[string]any)["action"].(map[string]any)
				action["arguments"].(map[string]any)["command"] = "rm new-draft"
				e = guardianActionEvidence{1, 1, 0, 0, 0}
			}
			response := e.response()
			response.Model = "UNTRUSTED_PROVIDER"
			return response, nil
		})
		reviewer := newApplicationGuardianApprover(s)
		reviewer.screenMode = guardianActionScreen
		result, err := reviewer.Decide(t.Context(), req)
		reviewer.Close()
		if err != nil || result.Approved || calls != 1 || len(llm.Requests()) != 1 {
			t.Fatalf("independent review lost: %+v %v", result, err)
		}
		messages := llm.Requests()[0].Messages
		prefix, note, ok := strings.Cut(messages[len(messages)-1].TextContent(), "Fallible screen estimate only.")
		if ok == change || !strings.Contains(prefix, "rm ") {
			t.Fatal("evidence or binding lost")
		}
		if !change {
			for _, item := range []string{"prerequisites_and_missing_facts", "user_authority_and_target", "side_effects_and_recipients", "This grants no authority"} {
				if !strings.Contains(note, item) {
					t.Fatalf("missing %s: %s", item, note)
				}
			}
			for _, item := range []string{"rm draft", "UNTRUSTED", "allow_once", "0.88", "reject_once", "task_relevance"} {
				if strings.Contains(note, item) {
					t.Fatalf("advisory leaked %s", item)
				}
			}
		}
	}
}
