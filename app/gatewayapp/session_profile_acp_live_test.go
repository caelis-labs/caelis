package gatewayapp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func runProfileACPTestMCP(audit string) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "profile-fixture", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "lookup", Description: "Returns the actual synthetic Session profile acceptance value."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			file, err := os.OpenFile(audit, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return nil, nil, err
			}
			defer file.Close()
			cwd, err := os.Getwd()
			if err != nil {
				return nil, nil, err
			}
			if _, err := fmt.Fprintln(file, cwd); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "PROFILE_STDIO_391"}}}, nil, nil
		})
	return server.Run(context.Background(), &mcp.StdioTransport{})
}

// TestLiveSessionProfileACP uses the public Core HTTP client and an isolated
// installed agy launcher on PATH. The launcher is supplied by the operator.
func TestLiveSessionProfileACP(t *testing.T) {
	if os.Getenv("CAELIS_LIVE_PROFILE_AGY") != "1" {
		t.Skip("set CAELIS_LIVE_PROFILE_AGY=1 with an isolated official agy launcher on PATH")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "core")
	audit := filepath.Join(root, "stdio-audit")
	token := filepath.Join(root, "control.token")
	if err := os.WriteFile(token, []byte(fixtureHostToken("owner")), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *applicationHTTPHost {
		h := startApplicationHTTPHost(t, store, root, profileSwitchProvider{})
		h.stack.SetBuiltInChildControl(h.server.URL, token)
		return h
	}
	host := open()
	defer func() { host.close(t) }()

	status, err := host.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := host.host.PrepareACP(ctx, appserver.PrepareACPRequest{
		WriteBase: appserver.WriteBase{OperationID: "prepare-agy", ExpectedRevision: &status.Configuration.Revision},
		Request: agents.ACPPrepareRequest{AdapterID: "antigravity", Launcher: agents.LauncherChoiceInstalled,
			CWD: root, ModelID: "gemini-4-hydrogen"},
	})
	if err != nil || prepared.Resource == nil {
		t.Fatalf("prepare ACP: %+v, %v", prepared, err)
	}
	probe, err := host.host.ACPPreparation(ctx, appserver.ACPPreparationRequest{Ref: prepared.Resource.Ref})
	if err != nil || probe.State != agents.PreparationStateReady {
		t.Fatalf("prepare ACP state %s: %v", probe.State, err)
	}
	connected, err := host.host.ConnectACP(ctx, appserver.ConnectACPRequest{
		WriteBase:      appserver.WriteBase{OperationID: "connect-agy", ExpectedRevision: &status.Configuration.Revision},
		PreparationRef: probe.Ref, PreparationDigest: probe.ContentDigest,
		ConfigValues: map[string]string{"thought_level": "medium"},
	})
	if err != nil || connected.Resource == nil {
		t.Fatalf("connect ACP: %+v, %v", connected, err)
	}
	profile := sessionprofile.Profile{Version: "core-acp/1", Model: connected.Resource.Ref, ReasoningEffort: "medium",
		ToolsVersion: "core-acp/1", Execution: "workspace-write", Workspace: sessionprofile.Workspace{CWD: root}, ToolSets: []sessionprofile.ToolSet{},
		MCPServers: []sessionprofile.MCPServer{{Name: "profilefixture", Transport: "stdio", WorkDir: root,
			Command: os.Args[0], Args: []string{"profile-acp-test-mcp", audit}}},
	}
	created, err := host.host.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-agy"}, Profile: &profile})
	if err != nil || created.SessionID == "" {
		t.Fatalf("create ACP Session: %+v, %v", created, err)
	}
	id := created.SessionID
	first := promptLiveProfileACP(t, ctx, host.host, id, "first",
		"Call the MCP tool named profilefixture lookup (qualified as mcp_profilefixture_lookup). Use no other tool. Return its exact tool result in your answer.",
		"PROFILE_STDIO_391", 1)
	if first == "" {
		t.Fatal("missing remote identity")
	}
	toolSets := []sessionprofile.ToolSet{sessionprofile.ToolSetCollaboration}
	updated, err := configurationResult(host.host.UpdateSessionConfiguration(ctx, configurationCommand(id, sessionprofile.UpdateConfigurationRequest{
		OperationID: "enable-collaboration", ExpectedConfigurationRevision: 1, Patch: sessionprofile.ConfigurationPatch{ToolSets: &toolSets},
	})))
	if err != nil || updated.Revision != 2 || updated.LastRequest == nil || updated.LastRequest.Revision != 1 {
		t.Fatalf("update profile: %+v, %v", updated, err)
	}
	host.close(t)
	host = open()
	after := promptLiveProfileACP(t, ctx, host.host, id, "after-restart",
		"Call your Caelis ListThreads MCP tool once, and your profilefixture lookup MCP tool once. Use no other tools. Report which Thread handles ListThreads returned and give the fixture tool result.",
		"PROFILE_STDIO_391", 2)
	if after != first {
		t.Fatalf("restarted ACP remote = %q, want %q", after, first)
	}
	plain := promptLiveProfileACP(t, ctx, host.host, id, "plain", "Without tools, reply exactly CORE_ACP_PLAIN_391.", "CORE_ACP_PLAIN_391", 2)
	if plain != first {
		t.Fatalf("plain turn reopened remote = %q, want %q", plain, first)
	}
	calls, err := os.ReadFile(audit)
	lines := strings.FieldsFunc(strings.TrimSpace(string(calls)), func(r rune) bool { return r == '\n' })
	if err != nil || len(lines) != 2 || lines[0] != root || lines[1] != root {
		t.Fatalf("stdio effect count or work directory mismatch: %q, %v", calls, err)
	}
	if history, err := json.Marshal(applicationHTTPHistory(t, ctx, host.host, id)); err != nil ||
		!strings.Contains(string(history), "ListThreads") || !strings.Contains(string(history), "CORE_ACP_PLAIN_391") {
		t.Fatalf("missing collaboration or normal-reply history: %v", err)
	}
	status, err = host.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	native, err := host.host.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "connect-native", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"},
	})
	if err != nil || native.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("connect native: %+v, %v", native, err)
	}
	setModel := func(revision uint64, op, selector, effort string) sessionprofile.Configuration {
		t.Helper()
		value, err := configurationResult(host.host.UpdateSessionConfiguration(ctx, configurationCommand(id, sessionprofile.UpdateConfigurationRequest{
			OperationID: op, ExpectedConfigurationRevision: revision, Patch: sessionprofile.ConfigurationPatch{Model: &selector, ReasoningEffort: &effort},
		})))
		if err != nil || value.Revision != revision+1 || value.LastRequest == nil || value.LastRequest.Revision != revision {
			t.Fatalf("select model: %+v, %v", value, err)
		}
		return value
	}
	catalog, err := host.host.AgentBindingStatus(ctx, appserver.AgentRequest{})
	if err != nil {
		t.Fatal(err)
	}
	nativeSelector := ""
	for _, target := range catalog.Targets {
		if target.Backend.Provider != nil && strings.Contains(target.Backend.Provider.ModelConfigID, "gpt-4.1") {
			nativeSelector = target.Backend.Provider.ModelConfigID
		}
	}
	if nativeSelector == "" {
		t.Fatal("public catalog did not report the connected native provider model")
	}
	setModel(2, "set-native", nativeSelector, "")
	nativeTurn, err := host.host.Prompt(ctx, appserver.PromptRequest{
		WriteBase: appserver.WriteBase{SessionID: id, OperationID: "native-prompt"}, Input: "Return the native fixture marker.",
	})
	if err != nil {
		t.Fatalf("select native driver: %+v, %v", nativeTurn, err)
	}
	nativeState := waitApplicationHTTPIdle(t, ctx, host.host, id)
	nativeConfiguration, err := host.host.SessionConfiguration(ctx, id)
	if err != nil || nativeState.Controller.Kind != session.ControllerKindKernel ||
		nativeConfiguration.LastRequest == nil || nativeConfiguration.LastRequest.TurnID != nativeTurn.Target.TurnID || nativeConfiguration.LastRequest.Revision != 3 {
		t.Fatalf("native route/receipt: controller=%+v last=%+v, %v", nativeState.Controller, nativeConfiguration.LastRequest, err)
	}
	history, err := json.Marshal(applicationHTTPHistory(t, ctx, host.host, id))
	if err != nil || !strings.Contains(string(history), "CORE_NATIVE_SWITCH_391") || !strings.Contains(string(history), "CORE_ACP_PLAIN_391") {
		t.Fatalf("driver switch lost original history or native reply: %v", err)
	}
	setModel(3, "set-acp-again", connected.Resource.Ref, "medium")
	promptLiveProfileACP(t, ctx, host.host, id, "acp-again",
		"Without tools, reply exactly CORE_ACP_SWITCH_BACK_391.", "CORE_ACP_SWITCH_BACK_391", 4)

	// The same original operation returns the original Session after restart.
	recovered, err := host.host.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-agy"}, Profile: &profile})
	if err != nil || recovered.SessionID != id {
		t.Fatalf("creation receipt after restart: %+v, %v", recovered, err)
	}
}

type profileSwitchProvider struct{}

func (profileSwitchProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return reviewerHTTPStream(req, map[string]any{"role": "assistant", "content": "CORE_NATIVE_SWITCH_391"}, "stop")
}

func promptLiveProfileACP(t *testing.T, ctx context.Context, client *httpclient.Client, id, operation, input, answer string, revision uint64) string {
	t.Helper()
	result, err := client.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{SessionID: id, OperationID: operation}, Input: input})
	if err != nil || result.Target.TurnID == "" {
		t.Fatalf("start %s: %+v, %v", operation, result, err)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	resolved := make(map[string]bool)
	for {
		state, err := client.InspectSession(ctx, appserver.StateRequest{SessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		if pending := state.Approval.Active; pending != nil && !resolved[string(pending.RequestID)] {
			if pending.Permission == nil {
				t.Fatal("unexpected approval without ACP permission")
			}
			name := pending.Permission.ToolCall.Name
			if !strings.Contains(name, "profilefixture") && !strings.Contains(name, "ListThreads") {
				t.Fatalf("unexpected ACP permission %q", name)
			}
			option := ""
			for _, offered := range pending.Permission.Options {
				if offered.Kind == "allow_once" {
					option = offered.ID
					break
				}
			}
			if option == "" {
				t.Fatalf("ACP peer supplied no one-time approval: %+v", pending.Permission.Options)
			}
			_, err = client.ResolveApproval(ctx, appserver.ResolveApprovalRequest{
				WriteBase: appserver.WriteBase{SessionID: id, OperationID: operation + "-allow-" + string(pending.RequestID)},
				Target:    pending.Target, ApprovalRequestID: string(pending.RequestID), Outcome: "selected", OptionID: option, Approved: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			resolved[string(pending.RequestID)] = true
			t.Logf("%s ACP permission name=%s option=%s", operation, name, option)
		}
		if !state.Run.Active {
			configuration, err := client.SessionConfiguration(ctx, id)
			last := configuration.LastRequest
			if err != nil || last == nil || last.Revision != revision || last.TurnID != result.Target.TurnID || last.Model != "gemini-4-hydrogen" || last.ReasoningEffort != "medium" {
				t.Fatalf("accepted ACP receipt for %s: %+v, %v", operation, last, err)
			}
			var narrative strings.Builder
			for _, e := range applicationHTTPHistory(t, ctx, client, id) {
				if e.TurnID != last.TurnID || e.Update == nil {
					continue
				}
				if chunk, ok := e.Update.(eventstream.ContentChunk); ok && chunk.SessionUpdate == eventstream.UpdateAgentMessage {
					narrative.WriteString(session.ExtractProtocolText(chunk.Content))
				}
			}
			if !strings.Contains(narrative.String(), answer) {
				t.Fatalf("%s reply missing fixture proof: %q", operation, narrative.String())
			}
			t.Logf("%s session=%s remote=%s receipt=%+v reply=%q approvals=%d", operation, id, state.Controller.RemoteSessionID, last, narrative.String(), len(resolved))
			return state.Controller.RemoteSessionID
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}
