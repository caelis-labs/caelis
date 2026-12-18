package gatewayapp_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/appserveradapter"
	"github.com/caelis-labs/caelis/internal/testenv"
)

// Use the production TUI adapter and typed HTTP client against one real Host.
// Compare both the provider envelope and the result of executing the tool.
func TestSessionAssemblyParityHTTP(t *testing.T) {
	if runtime.GOOS == "linux" && os.Getenv("CAELIS_TEST_APPLICATION_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_APPLICATION_NATIVE=1 for parity with the native Linux sandbox")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	testenv.SetHome(t, t.TempDir())
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"AGENTS.md": "SAME_INSTRUCTION_SENTINEL", "input.txt": "SAME_EXECUTION_SENTINEL"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	provider := &applicationHTTPModel{toolName: "Read", toolArgs: `{"path":"input.txt"}`}
	host := startApplicationHTTPHostWithSandbox(t, filepath.Join(root, "store"), workspace, provider, "")
	defer host.close(t)
	client := host.host
	status, err := client.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "parity-model", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"},
	}); err != nil {
		t.Fatal(err)
	}
	adapter, err := appserveradapter.NewAppServerAdapter(appserveradapter.AppServerAdapterConfig{WorkspaceDir: workspace, Surface: "tui", Sessions: client, Participants: client, SubagentInputs: client, Status: client, Configuration: client, Agents: client, Completion: client, Plugins: client})
	if err != nil {
		t.Fatal(err)
	}
	const input = "read the fixture"
	turn, err := adapter.Submit(ctx, controlprompt.Submission{Text: input})
	if err != nil {
		t.Fatal(err)
	}
	defer turn.Close()
	for range turn.Events() {
	}
	if provider.requestCount() != 2 || !bytes.Contains(provider.requestAt(0), []byte("SAME_INSTRUCTION_SENTINEL")) || !bytes.Contains(provider.requestAt(1), []byte("SAME_EXECUTION_SENTINEL")) {
		t.Fatalf("TUI did not complete both requests (%d)", provider.requestCount())
	}
	for _, surface := range []string{"ordinary", "profile"} {
		req := appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-" + surface}, CWD: workspace}
		if surface == "profile" {
			profile := applicationHTTPProfile()
			profile.ToolsVersion = ""
			profile.Execution = "workspace-write"
			profile.Workspace.CWD = workspace
			profile.Inherit.CWDInstructions = true
			profile.ToolSets = []sessionprofile.ToolSet{"fs", "shell", "planning", "web", "collaboration", "computer_use"}
			req.Profile, req.CWD = &profile, ""
		}
		created, err := client.CreateSession(ctx, req)
		if err != nil || created.Outcome != appserver.OutcomeCommitted {
			t.Fatalf("create %s: %+v %v", surface, created, err)
		}
		offset := provider.requestCount()
		promptAtomicCapabilityClientWithMCPApproval(t, ctx, client, created.SessionID, "submit-"+surface, input, "")
		if provider.requestCount() != offset+2 || !bytes.Contains(provider.requestAt(offset+1), []byte("SAME_EXECUTION_SENTINEL")) {
			t.Fatalf("%s did not execute Read", surface)
		}
		for i := range 2 {
			expected, actual := provider.requestAt(i), provider.requestAt(offset+i)
			if !bytes.Equal(expected, actual) {
				n := 0
				for n < min(len(expected), len(actual)) && expected[n] == actual[n] {
					n++
				}
				t.Fatalf("%s request %d differs at byte %d (lengths %d and %d)", surface, i, n, len(expected), len(actual))
			}
		}
	}
}
