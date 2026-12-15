package gatewayapp

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestApplicationACPPreparationKeepsExternalSessionOptions(t *testing.T) {
	resolver := &applicationTurnResolver{}
	cfg := controlassembly.AgentConfig{
		SessionOptions: agents.SessionOptions{
			ModelID: "gemini-4-hydrogen", ReasoningEffortConfigID: "thought_level",
			ConfigValues: map[string]string{"thought_level": "medium"},
		},
	}
	got, err := resolver.prepareACPEndpoint(t.Context(), "remote-session", cfg)
	if err != nil || got.ModelID != cfg.SessionOptions.ModelID ||
		got.ReasoningEffortConfigID != "thought_level" || got.ConfigValues["thought_level"] != "medium" {
		t.Fatalf("prepare external controller = %+v, %v", got, err)
	}
}

func TestSessionACPDeclarationsPreserveExplicitTransport(t *testing.T) {
	cwd := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	servers := []sessionprofile.MCPServer{
		{Name: "local", Transport: "stdio", Command: executable, WorkDir: cwd, Args: []string{"arg"}},
		{Name: "network", Transport: "streamable_http", URL: "https://example.invalid/mcp"},
		{Name: "events", Transport: "sse", URL: "https://example.invalid/events"},
	}
	got, err := sessionACPDeclarations(servers, cwd)
	if err != nil || len(got) != 3 || got[0].Stdio == nil || got[0].Stdio.Command != executable ||
		!slices.Equal(got[0].Stdio.Args, []string{"arg"}) || len(got[0].Stdio.Env) != 0 ||
		got[1].Http == nil || got[1].Http.Url != servers[1].URL || got[2].Sse == nil || got[2].Sse.Url != servers[2].URL {
		t.Fatalf("relay changed explicit declarations: %+v %v", got, err)
	}
	if _, err := sessionACPDeclarations(servers, t.TempDir()); err == nil {
		t.Fatal("unrepresentable stdio working directory was accepted")
	}
	servers[1].SourceConsents = []sessionprofile.MCPSourceConsent{{Tool: "lookup", Scope: "tool"}}
	if _, err := sessionACPDeclarations(servers, cwd); err == nil {
		t.Fatal("ACP accepted native MCP consent")
	}
	servers[1].SourceConsents = nil
	servers[1].Name = "caelis"
	if _, err := sessionACPDeclarations(servers, cwd); err == nil {
		t.Fatal("explicit service replaced the reserved Thread server")
	}
	servers[1].Name = "LOCAL"
	if _, err := sessionACPDeclarations(servers, cwd); err == nil {
		t.Fatal("case-equivalent declaration was accepted")
	}
}

func TestACPProfileMCPValidationUsesCanonicalDefaultWorkspace(t *testing.T) {
	fixture := newCodexTierFixture(t, codexTierHelperConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	workspace := fixture.stack.composition.workspace.CWD
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile := sessionprofile.Profile{
		Version: "test/1", Model: codexTierProfileTiered,
		ToolsVersion: "test/1", Execution: "workspace-write",
		MCPServers: []sessionprofile.MCPServer{
			{Name: "documents", Transport: "stdio", Command: executable, WorkDir: workspace},
		},
	}
	api := newWorkspaceRuntimeHTTPClient(t, fixture.stack, fixture.principal.ID)
	req := appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "profile-default-mcp"}, Profile: &profile}
	created, err := api.CreateSession(ctx, req)
	if err != nil || created.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("create with omitted cwd: %+v, %v", created, err)
	}
	again, err := api.CreateSession(ctx, req)
	if err != nil || again.SessionID != created.SessionID || again.Revision != created.Revision {
		t.Fatalf("identical create did not preserve its receipt: %+v, %v", again, err)
	}
	active, err := fixture.stack.composition.sessions.Session(ctx, session.SessionRef{SessionID: created.SessionID})
	if err != nil || sessionvisibility.HasLegacyApplicationMarker(active.Metadata) || active.Metadata[sessionprofile.CreationDigestMetadataKey] == nil {
		t.Fatalf("unexpected profile creation metadata: %v, %v", active.Metadata, err)
	}
	servers := []sessionprofile.MCPServer{{Name: "utilities", Transport: "stdio", Command: executable, WorkDir: workspace}}
	update, err := fixture.stack.SessionProfiles().UpdateSessionConfiguration(ctx, fixture.principal, appserver.UpdateSessionConfigurationRequest{
		WriteBase:                     appserver.WriteBase{OperationID: "profile-update-default-mcp", SessionID: created.SessionID},
		ExpectedConfigurationRevision: 1,
		Patch:                         sessionprofile.ConfigurationPatch{MCPServers: &servers},
	})
	if err != nil || update.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("update with omitted profile cwd: %+v, %v", update, err)
	}
}
