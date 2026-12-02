package gatewayapp

import (
	"os"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/sessionprofile"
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
	servers[1].Name = "caelis"
	if _, err := sessionACPDeclarations(servers, cwd); err == nil {
		t.Fatal("explicit service replaced the reserved Thread server")
	}
	servers[1].Name = "LOCAL"
	if _, err := sessionACPDeclarations(servers, cwd); err == nil {
		t.Fatal("case-equivalent declaration was accepted")
	}
}
