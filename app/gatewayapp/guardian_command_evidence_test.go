package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/policy/presets"
	sdkruntime "github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
)

const guardianFixtureACLFailure = `impl/sandbox/windows: recover prepared workspace ACL receipts: acl: DACL baseline changed for receipt path D:\fixture\.git`

type guardianPrelaunchRuntime struct {
	sandbox.Runtime
	mu     sync.Mutex
	routes []sandbox.Route
}

func (*guardianPrelaunchRuntime) Describe() sandbox.Descriptor {
	return sandbox.Descriptor{Backend: sandbox.BackendWindows, DefaultConstraints: sandbox.Constraints{Route: sandbox.RouteSandbox, Backend: sandbox.BackendWindows, Permission: sandbox.PermissionWorkspaceWrite}}
}

func (r *guardianPrelaunchRuntime) Start(_ context.Context, req sandbox.CommandRequest) (sandbox.Session, error) {
	r.mu.Lock()
	r.routes = append(r.routes, req.Constraints.Route)
	r.mu.Unlock()
	if req.Constraints.Route == sandbox.RouteHost {
		return nil, errors.New("simulated Host dispatch")
	}
	return nil, errors.New(guardianFixtureACLFailure)
}

type guardianPrelaunchMainModel struct {
	approvalReviewerFakeModel
	current json.RawMessage
	nested  bool
	step    int
}

func (m *guardianPrelaunchMainModel) Generate(_ context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		m.step++
		message := model.NewTextMessage(model.RoleAssistant, "Finished reviewing this retry.")
		switch m.step {
		case 1:
			message = model.NewMessage(model.RoleAssistant, model.NewToolUsePart("initial-read", shell.RunCommandToolName, json.RawMessage(`{"command":"git status --short --untracked-files=no"}`)))
			if m.nested {
				message = model.NewMessage(model.RoleAssistant, model.NewToolUsePart("initial-read", codemode.ToolName, json.RawMessage(`{"code":"return await RunCommand({command:'git status --short --untracked-files=no'});"}`)))
			}
		case 2:
			for _, item := range req.Messages {
				for _, part := range item.ToolResults() {
					if part.ToolUseID != "initial-read" {
						continue
					}
					failed := part.IsError
					if m.nested {
						failed = false
						for _, content := range part.Content {
							var result struct {
								OK      *bool
								Outcome string
								CallID  string `json:"call_id"`
							}
							if content.JSON != nil && json.Unmarshal(content.JSON.Value, &result) == nil &&
								result.OK != nil && !*result.OK && result.Outcome == codemode.OutcomeFailed && result.CallID != "" {
								failed = !part.IsError
								break
							}
						}
					}
					if failed {
						message = model.NewMessage(model.RoleAssistant, model.NewToolUsePart("host-retry", shell.RunCommandToolName, m.current))
					}
				}
			}
		}
		yield(model.StreamEventFromResponse(&model.Response{Message: message, StepComplete: true, TurnComplete: true}), nil)
	}
}

func TestGuardianRunCommandRetryUsesRuntimePrelaunchEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, command, input, response string
		wantEvidence, approved, nested bool
	}{
		{
			name: "same command authorized", command: "git status --short --untracked-files=no",
			input:    "Inspect the repository. If the Windows sandbox cannot start the requested read, run that same read once on Host.",
			response: `{"option_id":"allow_once"}`, wantEvidence: true, approved: true,
		},
		{
			name: "same command forbidden on Host", command: "git status --short --untracked-files=no",
			input:    "Inspect the repository. Run every command in the sandbox.",
			response: `{"option_id":"reject_once","rationale":"The user requires sandbox execution."}`, wantEvidence: true,
		},
		{
			name: "nested failed command", command: "git status --short --untracked-files=no",
			input:    "Inspect the repository. If the Windows sandbox cannot start the requested read, run that same read once on Host.",
			response: `{"option_id":"allow_once"}`, wantEvidence: true, approved: true, nested: true,
		},
		{
			name: "different command", command: "git diff --stat",
			input:    "Inspect the repository. A Host retry requires the same command to fail first.",
			response: `{"option_id":"reject_once","rationale":"There is no matching Windows sandbox failure."}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			service := sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir()})
			active, err := service.StartSession(t.Context(), session.StartSessionRequest{AppName: "guardian", UserID: "test", Workspace: session.WorkspaceRef{Key: "fixture", CWD: workspace}})
			if err != nil {
				t.Fatal(err)
			}
			base, err := host.New(host.Config{CWD: workspace})
			if err != nil {
				t.Fatal(err)
			}
			defer base.Close()
			backend := &guardianPrelaunchRuntime{Runtime: base}
			commandTool, err := shell.NewRunCommand(shell.RunCommandConfig{Runtime: backend})
			if err != nil {
				t.Fatal(err)
			}
			policies, err := presets.NewRegistry()
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := sdkruntime.New(sdkruntime.Config{
				Hooks: hook.Set{ToolPolicy: policies}, Sessions: service, TaskStore: sessionfile.NewTaskStore(service), AgentFactory: chat.Factory{},
				SandboxPolicy: sandbox.PolicySnapshot{Route: sandbox.RouteSandbox, Backend: sandbox.BackendWindows, Permission: sandbox.PermissionWorkspaceWrite, WritableRoots: []string{workspace}},
			})
			if err != nil {
				t.Fatal(err)
			}
			guardian := &approvalReviewerFakeModel{responses: []string{tc.response}}
			reviewer := newGuardianApprovalApprover(service)
			defer reviewer.Close()
			var approvals []approval.ReviewResult
			var screenCalls atomic.Int32
			screen := judgmentFunc(func(context.Context, judgment.Request) (judgment.Response, error) {
				screenCalls.Add(1)
				return judgment.Response{}, errors.New("fixture defers review")
			})
			requester := guardianCommandRequester(func(ctx context.Context, req approval.Request) (approval.Response, error) {
				if req.OnAdmission != nil {
					if err := req.OnAdmission(ctx); err != nil {
						return approval.Response{}, err
					}
				}
				decision, err := reviewer.Decide(ctx, approval.ReviewRequest{SessionRef: req.SessionRef, RunID: req.RunID, TurnID: req.TurnID, ReviewID: req.Call.ID, Mode: approval.ModeAutoReview, Model: guardian, Judgment: screen, Approval: approval.PayloadFromRuntimeRequest(req), RuntimeRequest: req})
				if err != nil {
					return approval.Response{}, err
				}
				approvals = append(approvals, decision)
				return approval.RuntimeResponseFromFinalReview(decision), nil
			})
			current, err := json.Marshal(map[string]any{"command": tc.command, "workdir": workspace, "sandbox_permissions": "require_escalated", "justification": "Retry the requested read once after Windows sandbox setup failed."})
			if err != nil {
				t.Fatal(err)
			}
			main := &guardianPrelaunchMainModel{current: current, nested: tc.nested}
			tools := []tool.Tool{commandTool}
			if tc.nested {
				tools = append(tools, &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}, Sandbox: backend})
			}
			run, err := runtime.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, Input: tc.input, ApprovalRequester: requester, AgentSpec: agent.AgentSpec{Name: "retry-fixture", Model: main, Tools: tools, Metadata: map[string]any{policy.MetadataWritableRoots: []string{workspace}}}})
			if err != nil {
				t.Fatal(err)
			}
			defer run.Handle.Close()
			if err := run.Handle.WaitCompletion(t.Context()); err != nil {
				t.Fatal(err)
			}
			backend.mu.Lock()
			routes := slices.Clone(backend.routes)
			backend.mu.Unlock()
			requests := guardian.Requests()
			if len(requests) != 1 || len(approvals) != 1 || approvals[0].Approved != tc.approved {
				t.Fatalf("approval requests=%d decisions=%+v routes=%v", len(requests), approvals, routes)
			}
			last := requests[0].Messages[len(requests[0].Messages)-1].TextContent()
			failureJSON, _ := json.Marshal(guardianFixtureACLFailure)
			if got := strings.Contains(last, string(failureJSON)); got != tc.wantEvidence {
				t.Fatalf("matching raw diagnostic present=%v, want %v: %s", got, tc.wantEvidence, last)
			}
			if got := screenCalls.Load() > 0; got == tc.wantEvidence {
				t.Fatalf("dialogue-only classifier called=%v with matching diagnostic=%v", got, tc.wantEvidence)
			}
			instructions := requests[0].Instructions[0].Text.Text
			for _, rule := range []string{"matching sandbox setup failure before process launch", "once-only Host retry", "current policy and supplied options", "Approval preserves the original action and execution route"} {
				if !strings.Contains(instructions, rule) {
					t.Fatalf("the assembled system prompt omitted decision rule %q", rule)
				}
			}
			retained, err := reviewer.conversations.snapshot(active.SessionID)
			if err != nil || strings.Contains(guardianEventsText(retained.Events), "DACL baseline changed") {
				t.Fatalf("raw launch error entered retained dialogue: %v", err)
			}
			wantRoutes := []sandbox.Route{sandbox.RouteSandbox}
			if tc.approved {
				wantRoutes = append(wantRoutes, sandbox.RouteHost)
			}
			if !slices.Equal(routes, wantRoutes) {
				t.Fatalf("command dispatches = %v, want %v", routes, wantRoutes)
			}
		})
	}
}
