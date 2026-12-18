package gatewayapp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func TestApplicationProfileBotToolSetsReachProviderAndCodeModeHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	const script = `
const contents = await Read({path:"example.txt"});
return {content:contents.data.content, marker:"BOT_FILE_" + "SOURCE"};
`
	for name, contents := range map[string]string{"fixture.js": script, "example.txt": "PROFILE_READ_OK"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	provider := &atomicCapabilityProvider{
		calls: map[string]struct{ name, args string }{
			"BOT_FILE":    {"js_exec", `{"file":"fixture.js"}`},
			"BOT_NO_FILE": {"js_exec", `{"file":"fixture.js"}`},
			"BOT_SEARCH":  {"WebSearch", `{"query":"unsupported fixture"}`},
		},
		scripts: map[string]string{
			"BOT_BIND": `
const savedProfileTools = {Read, WebSearch, RunCommand};
for (const name of [...Object.keys(savedProfileTools), "ViewImage"]) {
  if ((await tools.search({name})).name !== name || typeof tools.native[name] !== "function")
    throw Error("missing selected tool: " + name);
}
for (const name of ["ReadResource", "PublishArtifact"]) {
  if (typeof globalThis[name] !== "undefined" || typeof tools.native[name] !== "undefined" ||
      (await tools.search({name})).code !== "not_found" || (await tools.call(name, {})).code !== "not_found")
    throw Error("retired tool was installed: " + name);
}
if (typeof ListThreads !== "undefined" || typeof Plan !== "undefined")
  throw Error("unselected tool was installed");
return "BOT_BINDINGS_" + "OK";
`,
			"BOT_STALE": `
if (typeof savedProfileTools !== "object") throw Error("test lost the worker");
async function absent(call) {
  const result = await call();
  return result.ok === false && result.code === "not_found";
}
for (const [name, saved] of Object.entries(savedProfileTools)) {
  if (typeof globalThis[name] !== "undefined" || typeof tools.native[name] !== "undefined" ||
      !await absent(() => saved({})) || !await absent(() => tools.call(name,{})) ||
      !await absent(() => tools.search({name})))
    throw Error("removed tool remained reachable: " + name);
}
return "BOT_STALE_" + "BLOCKED";
`,
		},
	}
	host := startApplicationHTTPHost(t, filepath.Join(root, "store"), workspace, provider)
	defer host.close(t)
	client := host.host
	status, err := client.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	imageInput := true
	if _, err := client.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "bot-tool-sets-model", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY", ImageInput: &imageInput},
	}); err != nil {
		t.Fatal(err)
	}
	profile := applicationHTTPProfile()
	profile.Execution = "workspace-write"
	profile.Permissions.Mode = "danger-full-access"
	profile.Workspace.CWD = workspace
	profile.ToolSets = []sessionprofile.ToolSet{sessionprofile.ToolSetFS, sessionprofile.ToolSetWeb, sessionprofile.ToolSetShell}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "bot-tool-sets-create"}, Profile: &profile,
	})
	if err != nil || created.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create = %+v, %v", created, err)
	}
	sid := created.SessionID
	feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	botTools := []string{"Glob", "Grep", "Patch", "Read", "RunCommand", "Skill", "Task", "ViewImage", "WebFetch", "WebSearch", "Write", "js_exec"}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "bot-file", "BOT_FILE", "")
	checkProfileToolRequest(t, provider.lastRequest(), botTools, false, "BOT_FILE_SOURCE", "PROFILE_READ_OK")
	checkProfileFileSource(t, provider.lastRequest(), true)
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "bot-search", "BOT_SEARCH", "")
	checkProfileToolRequest(t, provider.lastRequest(), botTools, false, "unavailable", "WebFetch")
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "bot-bind", "BOT_BIND", "")
	checkProfileToolRequest(t, provider.lastRequest(), botTools, false, "BOT_BINDINGS_OK")

	empty := []sessionprofile.ToolSet{}
	changed, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "bot-tool-sets-to-minimal", ExpectedConfigurationRevision: 1,
		Patch: sessionprofile.ConfigurationPatch{ToolSets: &empty},
	})))
	if err != nil || changed.Revision != 2 {
		t.Fatalf("update = %+v, %v", changed, err)
	}
	minimal := []string{"Skill", "Task", "js_exec"}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "bot-stale", "BOT_STALE", "")
	checkProfileToolRequest(t, provider.lastRequest(), minimal, false, "BOT_STALE_BLOCKED")
	checkProfileFileSource(t, provider.lastRequest(), false)
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "bot-no-file", "BOT_NO_FILE", "")
	checkProfileToolRequest(t, provider.lastRequest(), minimal, false, "invalid_input")

	// Older workspace profiles relied on omission plus the native allowlist.
	profile.ToolSets = nil
	profile.NativeTools = []string{"RunCommand", "Task", "Read"}
	legacy, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "legacy-workspace-profile"}, Profile: &profile,
	})
	if err != nil || legacy.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create legacy profile = %+v, %v", legacy, err)
	}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, legacy.SessionID, "legacy-workspace-tools", "BASIC", "")
	checkProfileToolRequest(t, provider.lastRequest(), []string{
		"ListThreads", "Read", "ReadMessages", "ReadThread", "RunCommand", "SendMessage", "Skill", "StartThread", "Task", "WaitThread", "js_exec",
	}, true)
	checkProfileFileSource(t, provider.lastRequest(), false)
}

func TestApplicationProfileWebAndPlanToolsOnlyHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	const mimoModel = "mimo-v2.5-pro"
	provider := &atomicCapabilityProvider{
		calls: map[string]struct{ name, args string }{
			"PROFILE_PLAN":  {"Plan", `{"entries":[{"content":"Direct step","status":"in_progress"}]}`},
			"PROFILE_FETCH": {"WebFetch", `{"url":"http://127.0.0.1"}`},
		},
		scripts: map[string]string{"PROFILE_NESTED": `
for (const name of ["WebSearch","WebFetch","Plan"]) {
  if ((await tools.search({name})).name !== name || typeof tools.native[name] !== "function")
    throw Error("missing selected tool: " + name);
}
const search = await WebSearch({query:"profile native search fixture"});
const plan = await Plan({entries:[{content:"Nested step",status:"in_progress"}]});
return {search, plan, marker:"NESTED_PROFILE_" + "OK"};
`},
	}
	searchCalls := make(chan struct{}, 2)
	var ref session.SessionRef
	var sessions session.ManagedService
	ready := make(chan struct{})
	planSamples := make(chan string, 4)
	transport := profileFixtureTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var payload struct {
			Stream   bool                    `json:"stream"`
			Model    string                  `json:"model"`
			Tools    []struct{ Type string } `json:"tools"`
			Messages []struct {
				Role    string
				Content json.RawMessage
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		if !payload.Stream {
			if req.URL.String() != "https://api.xiaomimimo.com/v1/chat/completions" ||
				payload.Model != mimoModel || len(payload.Tools) != 1 || payload.Tools[0].Type != "web_search" ||
				len(payload.Messages) != 1 || string(payload.Messages[0].Content) != `"profile native search fixture"` {
				return nil, fmt.Errorf("unexpected provider-native request: %s %s", req.URL, raw)
			}
			searchCalls <- struct{}{}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{
  "model":"mimo-v2.5-pro","choices":[{"message":{"content":"PROFILE_NATIVE_SEARCH_OK",
  "annotations":[{"url":"https://example.com/fixture","title":"Source"}]}}]
}`)), Request: req}, nil
		}
		last := payload.Messages[len(payload.Messages)-1]
		if last.Role == "tool" && (strings.Contains(string(last.Content), "updated") || strings.Contains(string(last.Content), "NESTED_PROFILE_OK")) {
			<-ready
			state, err := sessions.SnapshotState(req.Context(), ref)
			if err != nil {
				return nil, err
			}
			sample, err := json.Marshal(state["plan"])
			if err != nil {
				return nil, err
			}
			planSamples <- string(sample)
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		return provider.RoundTrip(req)
	})
	host := startApplicationHTTPHost(t, filepath.Join(root, "store"), root, transport)
	defer host.close(t)
	sessions = host.stack.Sessions()
	client := host.host
	status, err := client.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "web-plan-model", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "xiaomi", Model: mimoModel, BaseURL: "https://api.xiaomimimo.com/v1", APIKey: "SYNTHETIC_ONLY"},
	}); err != nil {
		t.Fatal(err)
	}
	profile := applicationHTTPProfile()
	profile.Model = "xiaomi/" + mimoModel
	profile.ToolSets = []sessionprofile.ToolSet{sessionprofile.ToolSetWeb, sessionprofile.ToolSetPlanning}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "web-plan-create"}, Profile: &profile,
	})
	if err != nil || created.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create = %+v, %v", created, err)
	}
	ref = session.SessionRef{AppName: "caelis-test", UserID: "owner", SessionID: created.SessionID}
	close(ready)
	names := []string{"Plan", "Skill", "Task", "WebFetch", "WebSearch", "js_exec"}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, ref.SessionID, "web-plan-direct", "PROFILE_PLAN", "")
	checkProfileToolRequest(t, provider.lastRequest(), names, false, "updated")
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, ref.SessionID, "web-plan-nested", "PROFILE_NESTED", "")
	checkProfileToolRequest(t, provider.lastRequest(), names, false, "NESTED_PROFILE_OK", "PROFILE_NATIVE_SEARCH_OK", "https://example.com/fixture", "updated")
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, ref.SessionID, "web-plan-fetch", "PROFILE_FETCH", "")
	checkProfileToolRequest(t, provider.lastRequest(), names, false, "refusing to fetch private or local network")
	if len(searchCalls) != 1 {
		t.Fatalf("provider-native search calls = %d, want exactly one", len(searchCalls))
	}
	for _, step := range []string{"Direct step", "Nested step"} {
		select {
		case sample := <-planSamples:
			if !strings.Contains(sample, step) || !strings.Contains(sample, "in_progress") {
				t.Fatalf("Plan during provider continuation = %s, want %q in progress", sample, step)
			}
		default:
			t.Fatalf("missing active Plan during provider continuation for %q", step)
		}
	}
	state, err := sessions.SnapshotState(ctx, ref)
	if err != nil || state["plan"] != nil {
		t.Fatalf("finished Turn Plan = %v, %v", state["plan"], err)
	}
	events, err := sessions.Events(ctx, session.EventsRequest{SessionRef: ref})
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, event := range events {
		if event.Type == session.EventTypePlan && event.PlanPayload != nil && len(event.PlanPayload.Entries) == 1 {
			if event.Visibility != session.VisibilityCanonical || event.Scope.TurnID == "" {
				t.Fatalf("Plan was not committed to its Turn: %+v", event)
			}
			steps = append(steps, event.PlanPayload.Entries[0].Content)
		}
	}
	if !slices.Equal(steps, []string{"Direct step", "Nested step"}) {
		t.Fatalf("committed Plan entries = %v", steps)
	}
}

type profileFixtureTransport func(*http.Request) (*http.Response, error)

func (f profileFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func checkProfileFileSource(t *testing.T, request string, available bool) {
	t.Helper()
	var issued struct {
		Tools []struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
	}
	if err := json.Unmarshal([]byte(request), &issued); err != nil {
		t.Fatal(err)
	}
	for _, tool := range issued.Tools {
		if tool.Function.Name == "js_exec" {
			if _, file := tool.Function.Parameters.Properties["file"]; file != available {
				t.Fatalf("model js_exec file input=(%t), want %t", file, available)
			}
			return
		}
	}
	t.Fatal("js_exec is absent")
}

func checkProfileToolRequest(t *testing.T, request string, want []string, collaboration bool, markers ...string) {
	t.Helper()
	var issued struct {
		Tools []struct {
			Function struct{ Name string } `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role    string
			Content json.RawMessage
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request), &issued); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range issued.Tools {
		names = append(names, tool.Function.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Fatalf("provider tools = %v, want %v", names, want)
	}
	guidance := atomicSystemInstructions(t, request)
	if strings.Contains(guidance, "You are the root Session controller.") != collaboration ||
		strings.Contains(guidance, "Use SendMessage") != collaboration {
		t.Fatalf("unexpected collaboration instructions: %s", guidance)
	}
	last := issued.Messages[len(issued.Messages)-1]
	for _, marker := range markers {
		if last.Role != "tool" || !strings.Contains(string(last.Content), marker) {
			t.Fatalf("provider continuation lacks %q: %s", marker, last.Content)
		}
	}
}

func TestApplicationProfileToolSetsReachProviderAndCodeModeHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	store, workspace := filepath.Join(root, "store"), filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	skillRoot := filepath.Join(root, "skills", "atomic")
	writeAtomicSkill(t, skillRoot, "atomic-skill", "TOOL_SETS_SKILL_BODY")
	audit := filepath.Join(root, "mcp-audit")
	t.Setenv("CAELIS_ATOMIC_MCP_HELPER", "1")
	t.Setenv("CAELIS_ATOMIC_MCP_AUDIT", audit)
	provider := &atomicCapabilityProvider{scripts: map[string]string{
		"SETS_ON": `
const savedListThreads = ListThreads;
const entry = await tools.search({name:"ListThreads"});
if (entry.name !== "ListThreads") throw Error("missing collaboration entry");
await savedListThreads({});
return "TOOL_SETS_" + "ENABLED";
`,
		"SETS_OFF": `
for (const name of ["ReadResource", "PublishArtifact"]) {
  if (typeof globalThis[name] !== "undefined" || typeof tools.native[name] !== "undefined" ||
      (await tools.search({name})).code !== "not_found" || (await tools.call(name, {})).code !== "not_found")
    throw Error("retired tool was installed: " + name);
}
if (typeof ListThreads !== "undefined" || typeof tools.native.ListThreads !== "undefined")
  throw Error("collaboration binding survived");
const page = await tools.search({query:"ListThreads"});
if (page.tools.some(tool => tool.name === "ListThreads")) throw Error("collaboration was discovered");
if (typeof savedListThreads !== "function") throw Error("original worker was lost");
async function absent(call) {
  const result = await call();
  return result.ok === false && result.code === "not_found";
}
if (!await absent(() => savedListThreads({})) ||
    !await absent(() => tools.call("ListThreads",{})) ||
    !await absent(() => tools.search({name:"ListThreads"})))
  throw Error("removed collaboration remained reachable");
return "TOOL_SETS_" + "DISABLED";
`,
		"SETS_REOPENED": `
for (const name of ["ReadResource", "PublishArtifact"]) {
  if (typeof globalThis[name] !== "undefined" || typeof tools.native[name] !== "undefined" ||
      (await tools.search({name})).code !== "not_found" || (await tools.call(name, {})).code !== "not_found")
    throw Error("retired tool was installed: " + name);
}
if (typeof ListThreads !== "undefined") throw Error("collaboration was restored");
await tools.search({name:"documents__lookup"});
const document = await tools.call("documents__lookup",{});
const skill = await Skill({name:"atomic-skill"});
return {mcp:document.text, skill:skill.text, marker:"TOOL_SETS_" + "RECOVERED"};
`,
	}}
	host := startApplicationHTTPHost(t, store, workspace, provider)
	defer func() { host.close(t) }()
	status, err := host.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.host.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "tool-sets-model", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"},
	}); err != nil {
		t.Fatal(err)
	}
	client := host.host
	info, err := client.Initialize(ctx)
	if err != nil || !slices.Contains(info.Capabilities, sessionprofile.CapabilityToolSets) {
		t.Fatalf("tool sets capability = %+v, %v", info, err)
	}
	profile := applicationHTTPProfile()
	profile.SkillDirs = []string{skillRoot}
	profile.MCPServers = []sessionprofile.MCPServer{{
		Name: "documents", Transport: "stdio", Command: os.Args[0], Args: []string{"-test.run=^TestAtomicDocumentsMCPHelper$"}, WorkDir: root,
	}}
	unknown := []sessionprofile.ToolSet{"unknown"}
	invalid := profile
	invalid.ToolSets = unknown
	if bad, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "tool-sets-invalid-create"}, Profile: &invalid,
	}); err == nil && bad.Outcome == appserver.OutcomeCommitted {
		t.Fatalf("accepted unknown tool set on creation: %+v", bad)
	}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "tool-sets-create"}, Profile: &profile,
	})
	if err != nil || created.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create = %+v, %v", created, err)
	}
	sid := created.SessionID
	if _, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "invalid-tool-sets", ExpectedConfigurationRevision: 1,
		Patch: sessionprofile.ConfigurationPatch{ToolSets: &unknown},
	}))); err == nil {
		t.Fatal("accepted unknown tool set on update")
	}
	feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()

	checkProvider := func(collaboration bool, markers ...string) {
		t.Helper()
		want := []string{"Skill", "Task", "js_exec"}
		if collaboration {
			want = []string{"ListThreads", "ReadMessages", "ReadThread", "SendMessage", "Skill", "StartThread", "Task", "WaitThread", "js_exec"}
		}
		checkProfileToolRequest(t, provider.lastRequest(), want, collaboration, markers...)
	}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "sets-on", "SETS_ON", "")
	checkProvider(true, "TOOL_SETS_ENABLED")
	clear := []sessionprofile.ToolSet{}
	cleared, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "clear-tool-sets", ExpectedConfigurationRevision: 1,
		Patch: sessionprofile.ConfigurationPatch{ToolSets: &clear},
	})))
	if err != nil || cleared.Revision != 2 || cleared.Profile.ToolSets == nil || len(cleared.Profile.ToolSets) != 0 {
		t.Fatalf("clear tool sets = %+v, %v", cleared, err)
	}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "sets-off", "SETS_OFF", "")
	checkProvider(false, "TOOL_SETS_DISABLED")
	if err := feed.Subscription.Close(); err != nil {
		t.Fatal(err)
	}
	host.close(t)
	host = startApplicationHTTPHost(t, store, workspace, provider)
	client = host.host
	recovered, err := client.SessionConfiguration(ctx, sid)
	if err != nil || recovered.Revision != 2 || recovered.Profile.ToolSets == nil || len(recovered.Profile.ToolSets) != 0 {
		t.Fatalf("reopened selection = %+v, %v", recovered, err)
	}
	if count := promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "sets-reopened", "SETS_REOPENED", "allow_once"); count != 1 {
		t.Fatalf("MCP approvals = %d, want one", count)
	}
	checkProvider(false, "TOOL_SETS_RECOVERED", "documents_RESULT", "TOOL_SETS_SKILL_BODY")
	if calls := strings.Count(atomicAudit(audit), "documents:call:"); calls != 1 {
		t.Fatalf("MCP calls = %d, want exactly one", calls)
	}
	toolsVersion := "tool-sets/2"
	same, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "patch-without-tool-sets", ExpectedConfigurationRevision: 2,
		Patch: sessionprofile.ConfigurationPatch{ToolsVersion: &toolsVersion},
	})))
	if err != nil || same.Revision != 3 || same.Profile.ToolSets == nil || len(same.Profile.ToolSets) != 0 {
		t.Fatalf("patch omitting tool sets = %+v, %v", same, err)
	}
	collaboration := []sessionprofile.ToolSet{sessionprofile.ToolSetCollaboration}
	enabled, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "reenable-collaboration", ExpectedConfigurationRevision: 3,
		Patch: sessionprofile.ConfigurationPatch{ToolSets: &collaboration},
	})))
	if err != nil || enabled.Revision != 4 || !slices.Equal(enabled.Profile.ToolSets, collaboration) {
		t.Fatalf("reenable tool sets = %+v, %v", enabled, err)
	}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, sid, "sets-on-again", "SETS_ON", "")
	checkProvider(true, "TOOL_SETS_ENABLED")

	profile.ToolSets = []sessionprofile.ToolSet{}
	fresh, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "tool-sets-create-empty"}, Profile: &profile,
	})
	if err != nil || fresh.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create empty tool sets = %+v, %v", fresh, err)
	}
	promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, fresh.SessionID, "sets-empty", "BASIC", "")
	checkProvider(false)
}
