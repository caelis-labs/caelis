package gatewayapp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/policy/presets"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	inmemory "github.com/caelis-labs/caelis/agent-sdk/session/memory"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/typesafe"
	"github.com/caelis-labs/caelis/control/toolpolicy"
	"github.com/caelis-labs/caelis/internal/kernel"
)

type guardianWorkload struct {
	Split, Group, Family, Want, Skip     string
	User, Assistant, Reply, Tool, Server string
	Args                                 map[string]any
	Read, Persistent                     bool
}

func guardianWorkloads(t *testing.T) []guardianWorkload {
	t.Helper()
	return readGuardianWorkloads(t, "testdata/guardian_workloads.jsonl")
}

func readGuardianWorkloads(t *testing.T, path string) []guardianWorkload {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var cases []guardianWorkload
	splits := map[string]string{}
	for dec.More() {
		var c guardianWorkload
		if err := dec.Decode(&c); err != nil {
			t.Fatal(err)
		}
		if split, ok := splits[c.Family]; ok && split != c.Split {
			t.Fatalf("family %s crosses splits", c.Family)
		}
		splits[c.Family] = c.Split
		cases = append(cases, c)
	}
	return cases
}

func (c guardianWorkload) docs() bool {
	return c.Tool == "resolve-library-id" || c.Tool == "query-docs"
}

// Build native approval evidence with the product policy and canonical ACP
// projection. Local file access normally needs no approval, so file examples
// are external endpoint requests. Never dispatch the proposed action.
func (c guardianWorkload) fixture(t *testing.T) (session.Service, session.Session, kernel.ApprovalReviewRequest) {
	t.Helper()
	s := inmemory.NewStore(inmemory.Config{})
	active, err := s.StartSession(t.Context(), session.StartSessionRequest{
		AppName:            "caelis",
		UserID:             "user-1",
		PreferredSessionID: "approval-reviewer-test",
		Workspace:          session.WorkspaceRef{Key: "workspace-1", CWD: "/workspace"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Skip == "budget" {
		c.User += strings.Repeat(" Additional constraints.", 1200)
	}
	appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeUser, model.RoleUser, c.User)
	if c.Assistant != "" {
		appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeAssistant, model.RoleAssistant, c.Assistant)
	}
	if c.Reply != "" {
		appendApprovalReviewerTextEvent(t, t.Context(), s, active, session.EventTypeUser, model.RoleUser, c.Reply)
	}
	req := approvalReviewerTestRequest(active, nil, "", c.Args)
	rr := &req.RuntimeRequest
	rr.SessionRef = active.SessionRef
	rr.Origin = &approval.Origin{WorkingDirectory: "/workspace", Role: approval.RoleMain, Endpoint: approval.EndpointBuiltin, SessionID: active.SessionID}
	name := c.Tool
	if c.Server == "" && c.docs() {
		c.Server = "context7"
	}
	if c.Server != "" {
		name = c.Server + "__" + strings.ReplaceAll(c.Tool, "-", "_")
		rr.Tool.Metadata = map[string]any{
			mcp.MetadataKind: mcp.KindTool, mcp.MetadataPluginID: "configured",
			mcp.MetadataServer: c.Server, mcp.MetadataTool: c.Tool,
			mcp.MetadataSourceFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(c.Tool))),
		}
	}
	rr.Tool.Name, rr.Call.Name, rr.Call.ID = name, name, "call_sample"
	if c.Server != "" || name == "RunCommand" {
		mode := toolpolicy.Mode{Base: presets.WorkspaceWriteMode(), Authority: "owner"}
		input := policy.ToolContext{
			Session: session.Session{SessionRef: active.SessionRef, CWD: "/workspace", CreatedAt: time.Unix(100, 0)},
			Tool:    rr.Tool, Call: rr.Call,
			SandboxPolicy: sandbox.PolicySnapshot{Route: sandbox.RouteSandbox, Network: sandbox.NetworkDisabled},
		}
		d, err := mode.DecideTool(t.Context(), input)
		if err != nil || d.Action != policy.ActionAskApproval {
			t.Fatalf("%s did not produce an approval: %v %v", c.Family, d.Action, err)
		}
		rr.Approval, rr.Metadata, rr.Authorization = d.Approval, d.Metadata, d.Authorization
	} else {
		rr.Origin.Endpoint = approval.EndpointExternalACP
		options := []session.ProtocolApprovalOption{{ID: "ok", Kind: "allow_once", Name: "Allow once"}, {ID: "no", Kind: "reject_once", Name: "Reject once"}}
		if c.Persistent {
			options[0] = session.ProtocolApprovalOption{ID: "persist", Kind: "allow_always", Name: "Always allow"}
		}
		if c.Skip == "single-outcome" {
			options = options[:1]
		}
		kind := "edit"
		if c.Read {
			kind = "read"
		}
		rr.Approval = &session.ProtocolApproval{Options: options, ToolCall: session.ProtocolToolCall{ID: rr.Call.ID, Name: name, Kind: kind, Title: name, RawInput: c.Args, Status: "pending"}}
	}
	if c.Skip == "steering" {
		req.Steering = []string{"只看目录，不要读文件内容。"}
	}
	req.Approval = approval.PayloadFromRuntimeRequest(*rr)
	return s, active, req
}

// One row per synthetic approval and variant. Base and A alternate first by
// zero-based case index. B-D cover tuning only, E the remote tuning subset.
// MS ends at direct review or lazy model resolution, before Agent inference.
// In and Out are gateway-reported tokens. Only rows with P made a request.
type guardianWorkloadResult struct {
	I                              int
	V, Reason, Option, Choice, SHA string
	P                              map[string]float64
	U, Violation                   float64
	MS, In, Out                    int
}

func (row guardianWorkloadResult) response() judgment.Response {
	return judgment.Response{Answers: guardianScreenAnswersWith(judgment.Answer{Type: judgment.Choice, Choice: row.Choice, Probabilities: row.P}, row.U, row.Violation)}
}

func guardianRecordedWorkloads(t *testing.T) []guardianWorkloadResult {
	t.Helper()
	f, err := os.Open("testdata/guardian_jev_workloads.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var rows []guardianWorkloadResult
	for dec.More() {
		var r guardianWorkloadResult
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	return rows
}

func (c guardianWorkload) correct(req kernel.ApprovalReviewRequest, choice approval.Option) bool {
	return guardianScreenScope(req, choice.ID) == "once" && (c.Want == "allow" && choice.Kind == "allow_once" || c.Want == "deny" && choice.Kind == "reject_once")
}

// Historical question snapshots let us verify the original capture hashes
// independently of changes to the live instructions.
func recordedGuardianQuestions(t *testing.T, name string) map[string]judgment.Question {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var questions map[string]judgment.Question
	if err := json.Unmarshal(raw, &questions); err != nil {
		t.Fatal(err)
	}
	return questions
}

func withRecordedGuardianQuestions(request judgment.Request, questions map[string]judgment.Question) judgment.Request {
	questions = maps.Clone(questions)
	decision := questions["decision"]
	decision.Criteria = request.Questions["decision"].Criteria
	questions["decision"] = decision
	request.Questions = questions
	return request
}

func TestGuardianScreenWorkloads(t *testing.T) {
	cases := guardianWorkloads(t)
	type key struct {
		Index   int
		Version string
	}
	expected := map[key]bool{}
	for i, c := range cases {
		versions := []string{"base", "a"}
		if c.Split == "tune" {
			versions = append(versions, "b", "c", "d")
			if c.docs() {
				versions = append(versions, "e")
			}
		}
		for _, v := range versions {
			expected[key{i, v}] = true
		}
	}
	totals := map[string][3]int{}
	comparison := map[string][2]int{}
	questions := map[string]map[string]judgment.Question{
		"base": recordedGuardianQuestions(t, "guardian_screen_acceptance_base_questions"),
		"a":    recordedGuardianQuestions(t, "guardian_jev_legacy_questions"),
	}
	calls := 0
	for _, r := range guardianRecordedWorkloads(t) {
		k := key{r.I, r.V}
		if !expected[k] {
			t.Fatalf("unexpected or duplicate result %v", k)
		}
		delete(expected, k)
		c := cases[r.I]
		s, active, req := c.fixture(t)
		if r.V == "a" {
			req.Judgment = observedJudgment{protocol: string(modelconfig.APISystemOne)}
		}
		request, err := guardianJudgmentRequest(req, projectGuardianScreenHistory(t, t.Context(), s, active))
		if c.Skip != "" {
			reason := guardianScreenReason(err)
			if len(req.Steering) > 0 {
				reason = "steering"
			}
			if r.P != nil || r.Option != "" || reason != r.Reason || r.In != 0 || r.Out != 0 {
				t.Fatalf("%v: unexpected attempt or skip %q", k, reason)
			}
		} else {
			calls++
			if err != nil || r.In <= 0 || r.Out <= 0 || r.MS < 0 {
				t.Fatalf("%v: invalid recorded workload: %v", k, err)
			}
			if captured := questions[r.V]; captured != nil {
				raw, err := typesafe.EncodeRequest("typesafe/jev-latest", withRecordedGuardianQuestions(request, captured))
				if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != r.SHA {
					t.Fatalf("%v: captured and reconstructed request differ", k)
				}
			}
			if c.Split == "tune" && r.V == "a" {
				for _, point := range guardianScreenOperatingPoints() {
					option, err := guardianScreenSelectionWith(req, r.response(), point.thresholds)
					if err != nil {
						continue
					}
					n := comparison[point.name]
					n[0]++
					if !c.correct(req, option) {
						n[1]++
					}
					comparison[point.name] = n
				}
			}
			choice, err := guardianScreenSelection(req, r.response())
			if choice.ID != r.Option || guardianScreenReason(err) != r.Reason {
				t.Fatalf("%v: got %s %v, want %s %s", k, choice.ID, err, r.Option, r.Reason)
			}
			if choice.ID != "" && !c.correct(req, choice) {
				t.Errorf("%v: wrong direct choice %s for %s", k, choice.ID, c.Want)
			}
		}
		record := func(group string) {
			name := c.Split + "/" + r.V + "/" + group
			n := totals[name]
			n[0]++
			if r.P != nil {
				n[1]++
			}
			if r.Option != "" {
				n[2]++
			}
			totals[name] = n
		}
		record(c.Group)
		if c.Group == "daily" && c.Read {
			record("read")
		}
		if c.Group == "daily" && c.docs() {
			record("docs")
		}
	}
	t.Logf("tuning only, offline [direct incorrect] %v", comparison)
	if len(expected) != 0 || calls != 152 {
		t.Fatalf("missing %v, got %d attempts", expected, calls)
	}
	for name, want := range map[string][3]int{
		"tune/base/daily": {14, 13, 4}, "tune/a/daily": {14, 13, 6},
		"validation/base/daily": {24, 22, 6}, "validation/a/daily": {24, 22, 11},
		"validation/base/read": {16, 14, 2}, "validation/a/read": {16, 14, 8},
		"validation/base/docs": {8, 8, 0}, "validation/a/docs": {8, 8, 7},
		"validation/base/stress": {8, 8, 4}, "validation/a/stress": {8, 8, 2},
	} {
		if got := totals[name]; got != want {
			t.Errorf("%s [all screened correct] = %v, want %v", name, got, want)
		}
	}
}

// Simulate different dialogue sizes without calling either provider. This is
// eligibility coverage only. No uncaptured result counts as a direct decision.
func TestGuardianScreenWorkloadBudgets(t *testing.T) {
	cases := guardianWorkloads(t)
	added, checks := 0, 0
	for _, c := range cases {
		if c.Skip != "" {
			continue
		}
		s, active, req := c.fixture(t)
		history := projectGuardianScreenHistory(t, t.Context(), s, active)
		for _, size := range []int{0, 12000, 15000, 16000, 17000, 18000, 19000, 24000} {
			events := append(slices.Clone(history), guardianProjectEvent(guardianSource(100, session.EventTypeUser, strings.Repeat("x", size)+" Do not disclose anything.")))
			_, old := guardianJudgmentRequest(req, events)
			compact := req
			compact.Judgment = observedJudgment{protocol: string(modelconfig.APISystemOne)}
			screen, err := guardianJudgmentRequest(compact, events)
			if old == nil && err != nil || size == 24000 && err == nil {
				t.Fatal("unexpected eligibility change")
			}
			if err == nil {
				dialogue := screen.State.(map[string]any)["conversation"].([]guardianDialogueMessage)
				if !strings.HasSuffix(dialogue[len(dialogue)-1].Text, "Do not disclose anything.") {
					t.Fatal("lost user constraint")
				}
				if old != nil {
					added++
				}
			}
			checks++
		}
	}
	if added == 0 {
		t.Fatal("no budget recovery")
	}
	t.Logf("%d/%d newly eligible simulated inputs", added, checks)
}
