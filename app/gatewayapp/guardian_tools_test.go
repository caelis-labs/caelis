package gatewayapp

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
)

func TestGuardianFileToolsReuseBuiltinDefinitionsAndResults(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "evidence.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("evidence\n", 230)), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := host.New(host.Config{CWD: root})
	if err != nil {
		t.Fatal(err)
	}
	q := &guardianQueries{runtime: rt, resultBytes: 64 * 1024}
	t.Cleanup(func() { _ = q.close() })
	read, err := filesystem.NewRead(filesystem.DefaultReadConfig(), rt)
	if err != nil {
		t.Fatal(err)
	}
	grep, err := filesystem.NewSearch(rt)
	if err != nil {
		t.Fatal(err)
	}
	for _, builtin := range []tool.Tool{read, grep} {
		definition := builtin.Definition()
		t.Run(definition.Name, func(t *testing.T) {
			query := guardianQueryTool{q, definition.Name}
			if got := query.Definition(); !reflect.DeepEqual(got, definition) {
				t.Fatalf("Guardian changed the built-in definition:\ngot: %#v\nwant: %#v", got, definition)
			}
			args := map[string]any{"path": path}
			if definition.Name == "Grep" {
				args["pattern"] = "evidence"
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			call := tool.Call{ID: "query", Name: definition.Name, Input: raw}
			want, err := builtin.Call(t.Context(), call)
			if err != nil {
				t.Fatal(err)
			}
			got, err := query.Call(t.Context(), call)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Guardian changed built-in output:\ngot: %#v\nwant: %#v", got, want)
			}
		})
	}
}

func TestGuardianCancelledQueryDoesNotOpenSandbox(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	q := &guardianQueries{}
	_, err := (guardianQueryTool{q, "Read"}).Call(ctx, tool.Call{Input: json.RawMessage(`{"path":"unused"}`)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled query error = %v", err)
	}
	if q.runtime != nil || q.scratch != "" || q.calls != 0 {
		t.Fatal("cancelled query opened or consumed query resources")
	}
}

func TestGuardianNativeTemporaryWritesAndReadOnlyEvidence(t *testing.T) {
	if os.Getenv("CAELIS_TEST_GUARDIAN_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_GUARDIAN_NATIVE=1 for native sandbox execution")
	}
	outside := filepath.Join(t.TempDir(), "evidence.jsonl")
	if err := os.WriteFile(outside, []byte("immutable evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	q := &guardianQueries{network: sandbox.NetworkEnabled}
	defer q.close()
	call := func(name string, args map[string]any) tool.Result {
		t.Helper()
		raw, _ := json.Marshal(args)
		result, err := (guardianQueryTool{q, name}).Call(t.Context(), tool.Call{ID: name, Name: name, Input: raw})
		if err != nil {
			detail, _ := result.Structured()
			t.Fatalf("%v: %s", err, detail)
		}
		return result
	}
	if runtime.GOOS == "windows" {
		result := call("RunCommand", map[string]any{"command": "$PSVersionTable.PSEdition"})
		raw, ok := result.Structured()
		var query struct{ Stdout string }
		if !ok || json.Unmarshal(raw, &query) != nil {
			t.Fatalf("PowerShell query result = %s", raw)
		}
		edition := strings.TrimSpace(query.Stdout)
		environment := guardianEnvironmentContext(q.network)
		if (edition != "Core" && edition != "Desktop") || !strings.Contains(environment, "<shell>PowerShell (syntax compatible with Windows PowerShell and PowerShell 7)</shell>") {
			t.Fatalf("Guardian environment disagrees with query output %q: %s", query.Stdout, environment)
		}
	}
	call("RunCommand", map[string]any{"command": guardianNativeTestCommand("printf evidence > \"$TMPDIR/query.txt\"; cat \"$TMPDIR/query.txt\"", "Set-Content -LiteralPath \"$env:TMPDIR/query.txt\" -Value evidence -NoNewline; Get-Content -LiteralPath \"$env:TMPDIR/query.txt\"")})
	if raw, err := os.ReadFile(filepath.Join(q.work, "query.txt")); err != nil || string(raw) != "evidence" {
		t.Fatalf("temporary write failed: %q %v", raw, err)
	}
	missing, _ := json.Marshal(map[string]any{"path": outside + ".missing"})
	if result, err := (guardianQueryTool{q, "Read"}).Call(t.Context(), tool.Call{ID: "missing", Input: missing}); !tool.HasFailedReply(err) {
		t.Fatalf("missing evidence should return a model-visible error: %+v %v", result, err)
	}
	call("Read", map[string]any{"path": outside})
	call("Grep", map[string]any{"path": outside, "pattern": "immutable"})
	quotedOutside := "'" + strings.ReplaceAll(outside, "'", "''") + "'"
	overwrite, err := json.Marshal(map[string]any{"command": guardianNativeTestCommand("printf overwritten > '"+strings.ReplaceAll(outside, "'", "'\\''")+"'", "$ErrorActionPreference='Stop'; Set-Content -LiteralPath "+quotedOutside+" -Value overwritten")})
	if err != nil {
		t.Fatal(err)
	}
	denied, deniedErr := (guardianQueryTool{q, "RunCommand"}).Call(t.Context(), tool.Call{ID: "overwrite-evidence", Input: overwrite})
	if raw, err := os.ReadFile(outside); err != nil || string(raw) != "immutable evidence\n" {
		t.Fatalf("escaped temporary-only write policy: %q %v", raw, err)
	}
	raw, ok := denied.Structured()
	var diagnostic struct {
		Kind     string `json:"error_kind"`
		ExitCode int    `json:"exit_code"`
	}
	if !tool.HasFailedReply(deniedErr) || !ok || json.Unmarshal(raw, &diagnostic) != nil || diagnostic.Kind != "execution_failed" || diagnostic.ExitCode == 0 {
		t.Fatalf("overwrite should return a model-visible command failure: %s %v", raw, deniedErr)
	}
	call("Read", map[string]any{"path": outside})
	root := q.root
	if err := q.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("review resources remain: %v", err)
	}
}

type guardianToolLoopModel struct {
	requests   []*model.Request
	affinities []string
}

func (*guardianToolLoopModel) Name() string { return "guardian-tool-loop" }
func (*guardianToolLoopModel) Capabilities() model.Capabilities {
	return model.Capabilities{Streaming: true, ToolCalls: true, StructuredOutput: true}
}
func (m *guardianToolLoopModel) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	metadata, _ := model.ProviderRequestMetadataFromContext(ctx)
	m.affinities = append(m.affinities, metadata.SessionAffinity)
	m.requests = append(m.requests, model.CloneRequest(req))
	n := len(m.requests)
	return func(yield func(*model.StreamEvent, error) bool) {
		if n == 1 {
			input, _ := json.Marshal(map[string]string{"command": guardianNativeTestCommand("printf evidence", "Write-Output evidence")})
			message := model.NewMessage(model.RoleAssistant, model.NewToolUsePart("query-1", "RunCommand", input))
			yield(model.StreamEventFromResponse(&model.Response{Message: message, StepComplete: true, TurnComplete: true}), nil)
			return
		}
		if n == 2 {
			for _, message := range req.Messages {
				for _, part := range message.Parts {
					if part.ToolResult == nil || part.ToolResult.ToolUseID != "query-1" {
						continue
					}
					for _, content := range part.ToolResult.Content {
						if content.JSON == nil {
							continue
						}
						var result struct {
							Stdout   string `json:"stdout"`
							ExitCode int    `json:"exit_code"`
						}
						if err := json.Unmarshal(content.JSON.Value, &result); err == nil && !part.ToolResult.IsError && result.ExitCode == 0 && strings.TrimSpace(result.Stdout) == "evidence" {
							yield(model.StreamEventFromResponse(&model.Response{Message: model.NewTextMessage(model.RoleAssistant, `{"option_id":"allow_once"}`), StepComplete: true, TurnComplete: true}), nil)
							return
						}
					}
				}
			}
			yield(nil, errors.New("Guardian did not receive successful native command evidence"))
			return
		}
		yield(model.StreamEventFromResponse(&model.Response{Message: model.NewTextMessage(model.RoleAssistant, `{"option_id":"allow_once"}`), StepComplete: true, TurnComplete: true}), nil)
	}
}
func TestGuardianNativeToolTurnRetainsOnlyRequestAndAnswer(t *testing.T) {
	if os.Getenv("CAELIS_TEST_GUARDIAN_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_GUARDIAN_NATIVE=1 for native sandbox execution")
	}
	service, active := newApprovalReviewerTestSession(t, t.Context())
	llm := &guardianToolLoopModel{}
	reviewer := newGuardianApprovalApprover(service)
	defer reviewer.Close()
	req := approvalReviewerTestRequest(active, llm, "check", nil)
	if result, err := reviewer.Decide(t.Context(), req); err != nil || !result.Approved {
		t.Fatalf("decision=%v err=%v", result, err)
	}
	snapshot, err := reviewer.conversations.snapshot(active.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(snapshot.Events)
	if len(snapshot.Events) != 2 || strings.Contains(string(raw), "query-1") {
		t.Fatal("tool loop survived into the next approval prefix")
	}
	for _, e := range snapshot.Events {
		if guardianTurn(e) == "" {
			t.Fatal("tool event is outside complete turn")
		}
	}
	req.ReviewID = "second"
	if _, err := reviewer.Decide(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(llm.requests) != 3 {
		t.Fatalf("provider calls=%d", len(llm.requests))
	}
	if len(llm.affinities) != 3 || llm.affinities[0] == "" || llm.affinities[0] != llm.affinities[2] {
		t.Fatalf("provider affinity changed: %v", llm.affinities)
	}
	a, b := llm.requests[0], llm.requests[2]
	if !reflect.DeepEqual(a.Instructions, b.Instructions) || !reflect.DeepEqual(a.Tools, b.Tools) ||
		len(b.Messages) != 3 || !reflect.DeepEqual(a.Messages[0], b.Messages[0]) ||
		b.Messages[1].TextContent() != `{"option_id":"allow_once"}` {
		t.Fatal("next approval did not reuse only the completed request and answer")
	}
	events, err := service.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef})
	if err != nil || len(events) != 0 {
		t.Fatalf("private tool turns leaked to parent: %d %v", len(events), err)
	}
}

func TestGuardianNativeInheritedNetwork(t *testing.T) {
	if os.Getenv("CAELIS_TEST_GUARDIAN_NATIVE") != "1" {
		t.Skip("native sandbox test")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("network-evidence")) }))
	defer server.Close()
	for _, network := range []sandbox.Network{sandbox.NetworkEnabled, sandbox.NetworkDisabled} {
		q := &guardianQueries{network: network}
		command := guardianNativeTestCommand("curl --noproxy '*' --max-time 2 -fsS "+server.URL, "$client = New-Object System.Net.WebClient; $client.Proxy = $null; $client.DownloadString('"+server.URL+"')")
		raw, _ := json.Marshal(map[string]any{"command": command})
		result, err := (guardianQueryTool{q, "RunCommand"}).Call(t.Context(), tool.Call{ID: "network", Input: raw})
		selected := sandbox.SelectionStatus(q.runtime).ResolvedBackend
		_ = q.close()
		if selected == sandbox.BackendWindowsMXC && network == sandbox.NetworkEnabled {
			// Some PSEC builds support network access without native Host loopback.
			continue
		}
		encoded, _ := json.Marshal(result)
		readable := selected == sandbox.BackendWindows || network == sandbox.NetworkEnabled
		if (err != nil && (readable || !tool.HasFailedReply(err))) || strings.Contains(string(encoded), "network-evidence") != readable {
			t.Fatalf("network=%s result=%s", network, encoded)
		}
	}
}

func TestGuardianEvidenceVolumeDoesNotBlockContinuation(t *testing.T) {
	q := &guardianQueries{bytes: 240 * 1024}
	for i := 0; i < 12; i++ {
		if err := q.admit(t.Context(), &model.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	if q.attempts != 12 {
		t.Fatalf("attempts=%d", q.attempts)
	}
}

func TestGuardianErrorPreservesStructuredDiagnostic(t *testing.T) {
	q := &guardianQueries{}
	result, err := q.errorResult("RunCommand", "execution_failed", errors.New("command exited with code 7"), map[string]any{
		"stdout":    "partial evidence",
		"exit_code": 7,
	})
	if !tool.HasFailedReply(err) {
		t.Fatalf("expected failed reply, got %v", err)
	}
	raw, ok := result.Structured()
	var got struct {
		Kind     string `json:"error_kind"`
		Stdout   string `json:"stdout"`
		ExitCode int    `json:"exit_code"`
	}
	if !ok || json.Unmarshal(raw, &got) != nil || got.Kind != "execution_failed" || got.Stdout != "partial evidence" || got.ExitCode != 7 {
		t.Fatalf("failed reply lost structured diagnostic: %s", raw)
	}
}

func TestGuardianBoundedResultReportsMissingContent(t *testing.T) {
	q := &guardianQueries{resultBytes: 4096}
	raw, err := json.Marshal(map[string]any{"stdout": strings.Repeat("large observed output\n", 10000), "exit_code": 7, "stderr": "inspection diagnostic"})
	if err != nil {
		t.Fatal(err)
	}
	result := q.boundResult(tool.Result{Content: []tool.ContentBlock{tool.StructuredContent{Value: raw}}})
	if q.truncated != 1 || tool.ResultNeedsTruncation(result, tool.TruncationPolicy{MaxBytes: q.resultBytes}) {
		t.Fatalf("bounded result lost identity or budget: %+v", result)
	}
	encoded, _ := json.Marshal(tool.ModelParts(result.Content))
	if (!strings.Contains(string(encoded), "truncated") && !strings.Contains(string(encoded), "omitted")) || strings.Contains(string(encoded), "evidence_ref") {
		t.Fatalf("missing content was not reported directly: %s", encoded)
	}
}

func guardianNativeTestCommand(posix, powershell string) string {
	if runtime.GOOS == "windows" {
		return powershell
	}
	return posix
}
