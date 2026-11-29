package gatewayapp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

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
if (typeof ListThreads !== "undefined" || typeof tools.native.ListThreads !== "undefined")
  throw Error("collaboration binding survived");
const page = await tools.search({query:"ListThreads"});
if (page.tools.some(tool => tool.name === "ListThreads")) throw Error("collaboration was discovered");
if (typeof savedListThreads !== "function") throw Error("original worker was lost");
async function absent(call) {
  try { await call(); } catch (error) { return error.code === "not_found"; }
  return false;
}
if (!await absent(() => savedListThreads({})) ||
    !await absent(() => tools.call("ListThreads",{})) ||
    !await absent(() => tools.search({name:"ListThreads"})))
  throw Error("removed collaboration remained reachable");
return "TOOL_SETS_" + "DISABLED";
`,
		"SETS_REOPENED": `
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
	profile.ToolSets = []sessionprofile.ToolSet{sessionprofile.ToolSetCollaboration}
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
		request := provider.lastRequest()
		var issued struct {
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			}
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.Unmarshal([]byte(request), &issued); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range issued.Tools {
			names = append(names, tool.Function.Name)
		}
		slices.Sort(names)
		want := []string{"Skill", "Task", "js_exec"}
		if collaboration {
			want = []string{"ListThreads", "ReadMessages", "ReadThread", "SendMessage", "Skill", "StartThread", "Task", "WaitThread", "js_exec"}
		}
		if !slices.Equal(names, want) {
			t.Fatalf("provider tools = %v, want %v", names, want)
		}
		guidance := atomicSystemInstructions(t, request)
		if strings.Contains(guidance, "You are the root Session controller.") != collaboration ||
			strings.Contains(guidance, "Use SendMessage") != collaboration {
			t.Fatalf("unexpected collaboration guidance: %s", guidance)
		}
		last := issued.Messages[len(issued.Messages)-1]
		for _, marker := range markers {
			if last.Role != "tool" || !strings.Contains(string(last.Content), marker) {
				t.Fatalf("provider continuation lacks %q: %s", marker, last.Content)
			}
		}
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
	enabled, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
		OperationID: "reenable-collaboration", ExpectedConfigurationRevision: 2,
		Patch: sessionprofile.ConfigurationPatch{ToolSets: &profile.ToolSets},
	})))
	if err != nil || enabled.Revision != 3 || !slices.Equal(enabled.Profile.ToolSets, profile.ToolSets) {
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
