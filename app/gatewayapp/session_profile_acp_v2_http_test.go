package gatewayapp_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/acptest/draftpeer"
)

func TestSessionProfileACPV2AdmissionAndRecovery(t *testing.T) {
	// The standard ACP profile activates the native workspace sandbox and uses
	// manual approvals. Run in the native acceptance lane with that sandbox.
	if os.Getenv("CAELIS_TEST_APPLICATION_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_APPLICATION_NATIVE=1 for ACP profile admission with the native sandbox")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	audit := filepath.Join(root, "audit")
	host := startApplicationHTTPHost(t, store, root, nil)
	defer func() { host.close(t) }()
	client := host.host
	status, err := client.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := client.PrepareACP(ctx, appserver.PrepareACPRequest{
		WriteBase: appserver.WriteBase{OperationID: "prepare-v2", ExpectedRevision: &status.Configuration.Revision},
		Request: agents.ACPPrepareRequest{AdapterID: "custom", Launcher: agents.LauncherChoiceCommand, CWD: root, ModelID: "fixture-model",
			CommandLine: strconv.Quote(os.Args[0]) + " profile-acp-v2-peer " + strconv.Quote(audit)},
	})
	if err != nil || prepared.Resource == nil {
		t.Fatalf("prepare peer: %+v, %v", prepared, err)
	}
	probe, err := client.ACPPreparation(ctx, appserver.ACPPreparationRequest{Ref: prepared.Resource.Ref})
	if err != nil || probe.State != agents.PreparationStateReady {
		t.Fatalf("prepare peer state: %+v, %v", probe, err)
	}
	connected, err := client.ConnectACP(ctx, appserver.ConnectACPRequest{
		WriteBase:      appserver.WriteBase{OperationID: "connect-v2", ExpectedRevision: &status.Configuration.Revision},
		PreparationRef: probe.Ref, PreparationDigest: probe.ContentDigest,
	})
	if err != nil || connected.Resource == nil {
		t.Fatalf("connect peer: %+v, %v", connected, err)
	}
	servers := func(name string) []sessionprofile.MCPServer {
		return []sessionprofile.MCPServer{{Name: name, Transport: "stdio", Command: os.Args[0],
			Args: []string{"profile-acp-test-mcp", filepath.Join(root, "mcp-audit")}, WorkDir: root}}
	}
	profile := sessionprofile.Profile{Version: "acp-v2/1", Model: connected.Resource.Ref, ToolsVersion: "tools/1",
		Execution: "workspace-write", Workspace: sessionprofile.Workspace{CWD: root},
		ToolSets: []sessionprofile.ToolSet{}, MCPServers: servers("first")}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-v2"}, Profile: &profile})
	if err != nil || created.SessionID == "" {
		t.Fatalf("create: %+v, %v", created, err)
	}
	id := created.SessionID
	checkPresentation := func() {
		t.Helper()
		snapshot, err := client.PresentationSnapshot(ctx, appserver.PresentationRequest{SessionID: id})
		if err != nil || snapshot.Models == nil || snapshot.Models.CurrentModelID != profile.Model ||
			len(snapshot.Models.AvailableModels) != 0 || slices.ContainsFunc(snapshot.Commands, func(command appserver.PresentationCommand) bool {
			return command.Name == "compact"
		}) {
			t.Fatalf("explicit ACP presentation advertises the wrong model or commands: %+v, %v", snapshot, err)
		}
	}
	checkPresentation()
	db, err := sql.Open("sqlite", filepath.Join(store, "control", "control.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE acp_test_admission_writes(turn TEXT);
		CREATE TRIGGER acp_test_count_admission AFTER UPDATE OF body ON session_configurations
		WHEN json_extract(NEW.body, '$.last_request.turn_id') IS NOT NULL
		BEGIN
			INSERT INTO acp_test_admission_writes VALUES (json_extract(NEW.body, '$.last_request.turn_id'));
		END;
	`); err != nil {
		t.Fatal(err)
	}
	prompt := func(operation string) appserver.CommandResult {
		t.Helper()
		result, err := client.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{SessionID: id, OperationID: operation}, Input: operation})
		if err != nil || result.Target.TurnID == "" {
			t.Fatalf("prompt %s: %+v, %v", operation, result, err)
		}
		return result
	}
	config := func() sessionprofile.Configuration {
		t.Helper()
		cfg, err := client.SessionConfiguration(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	update := func(revision uint64, name string) {
		t.Helper()
		next := servers(name)
		cfg, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(id, sessionprofile.UpdateConfigurationRequest{
			OperationID: "configure-" + name, ExpectedConfigurationRevision: revision,
			Patch: sessionprofile.ConfigurationPatch{MCPServers: &next},
		})))
		if err != nil || cfg.Revision != revision+1 {
			t.Fatalf("configure %s: %+v, %v", name, cfg, err)
		}
	}
	first := prompt("hold")
	feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	var last sessionprofile.RequestConfiguration
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		cfg := config()
		state, err := client.InspectSession(ctx, appserver.StateRequest{SessionID: id})
		if err != nil || !state.Run.Active {
			t.Fatalf("Turn must still be active: run=%+v, %v", state.Run, err)
		}
		if cfg.LastRequest != nil && state.Approval.Active != nil {
			last = *cfg.LastRequest
			if last.TurnID != first.Target.TurnID || last.RequestID != first.Target.TurnID || last.Revision != 1 || last.Model != "fixture-model" || last.ToolsVersion != "tools/1" {
				t.Fatalf("active Turn admission = %+v", last)
			}
			// Keep the original accepted Turn active across a desired config update.
			update(1, "second")
			pending := state.Approval.Active
			if _, err := client.ResolveApproval(ctx, appserver.ResolveApprovalRequest{
				WriteBase: appserver.WriteBase{SessionID: id, OperationID: "allow-v2"},
				Target:    pending.Target, ApprovalRequestID: string(pending.RequestID), Outcome: "selected", OptionID: "native-allow", Approved: true,
			}); err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("v2 admission was not readable before settlement")
		case <-ticker.C:
		}
	}
	waitApplicationHTTPIdle(t, ctx, client, id)
	again := prompt("hold")
	if first.Target != again.Target {
		t.Fatalf("duplicate operation returned a new target: %+v", again)
	}
	unchanged := func(want sessionprofile.RequestConfiguration) {
		t.Helper()
		if got := config().LastRequest; got == nil || *got != want {
			t.Fatalf("original admission was lost or rewritten: got %+v, want %+v", got, want)
		}
		var writes int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM acp_test_admission_writes WHERE turn = ?", want.TurnID).Scan(&writes); err != nil || writes != 1 {
			t.Fatalf("Turn %s admission writes = %d, %v", want.TurnID, writes, err)
		}
	}
	unchanged(last)

	// Same Host, new MCP declaration. The original remote Session must resume
	// before dispatch. Both rejection and a missing v2 receipt preserve last_request.
	for _, operation := range []string{"reject", "missing-id"} {
		prompt(operation)
		waitApplicationHTTPIdle(t, ctx, client, id)
		unchanged(last)
	}
	update(2, "peer_rejects")
	prompt("bad-resume")
	waitApplicationHTTPIdle(t, ctx, client, id)
	unchanged(last)
	beforeRestart := waitApplicationHTTPIdle(t, ctx, client, id)
	_ = feed.Subscription.Close()
	host.close(t)
	restartWorkspace := filepath.Join(root, "restart-workspace")
	if err := os.Mkdir(restartWorkspace, 0700); err != nil {
		t.Fatal(err)
	}
	host = startApplicationHTTPHost(t, store, restartWorkspace, nil)
	client = host.host
	reopened, err := client.InspectSession(ctx, appserver.StateRequest{SessionID: id})
	if err != nil || reopened.CWD != root || reopened.Controller.Kind != session.ControllerKindACP ||
		!reflect.DeepEqual(reopened.Controller, beforeRestart.Controller) {
		t.Fatalf("restart lost original workspace or ACP controller: %+v, %v", reopened, err)
	}
	checkPresentation()
	update(3, "corrected")
	resumed := prompt("corrected-turn")
	state := waitApplicationHTTPIdle(t, ctx, client, id)
	cfg := config()
	if cfg.LastRequest == nil || cfg.LastRequest.Revision != 4 || cfg.LastRequest.TurnID != resumed.Target.TurnID ||
		state.Controller.RemoteSessionID != "profile-v2-remote" {
		t.Fatalf("corrected configuration lost original remote or receipt: controller=%+v config=%+v", state.Controller, cfg)
	}
	unchanged(*cfg.LastRequest)

	closed, err := client.CloseSession(ctx, appserver.CloseSessionRequest{WriteBase: appserver.WriteBase{
		SessionID: id, OperationID: "close-v2", ExpectedRevision: &state.Revision,
	}})
	if err != nil || closed.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("close: %+v, %v", closed, err)
	}
	binding, err := client.SessionProfile(ctx, id)
	if err != nil || !binding.Archived {
		t.Fatalf("closed profile was not archived: %+v, %v", binding, err)
	}
	history := applicationHTTPHistory(t, ctx, client, id)
	sawOriginal := false
	for _, event := range history {
		sawOriginal = sawOriginal || event.TurnID == first.Target.TurnID
	}
	if !sawOriginal {
		t.Fatal("closed Session lost the original Turn in canonical history")
	}
	if _, err := client.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{SessionID: id, OperationID: "after-close"}, Input: "after-close"}); err == nil {
		t.Fatal("archived Session accepted new work")
	}
	unchanged(*cfg.LastRequest)
	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatal(err)
	}
	events := strings.Split(strings.TrimSpace(string(raw)), "\n")
	expectedTail := "new:first\nprompt:hold\nresume:second\nprompt:reject\nprompt:missing-id\nresume:peer_rejects\nresume:corrected\nprompt:corrected-turn"
	if got := strings.Join(events, "\n"); !strings.HasSuffix(got, expectedTail) || strings.Count(got, "new:first\n") != 1 {
		t.Fatalf("unexpected ACP setup or redispatch:\n%s", got)
	}
}

func runProfileACPV2Peer(audit string) error {
	record := func(event string) error {
		file, err := os.OpenFile(audit, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = fmt.Fprintln(file, event)
		return err
	}
	peer := &draftpeer.Peer{SessionID: "profile-v2-remote", MCP: &v2.McpCapabilities{Stdio: &v2.McpStdioCapabilities{}}}
	modelCategory := v2.SessionConfigOptionCategory("model")
	choices := v2.SessionConfigSelectOptionsUngrouped{{Value: "fixture-model", Name: "Fixture"}}
	options := []v2.SessionConfigOption{{Select: &v2.SessionConfigOptionSelect{
		ConfigId: "model", Name: "Model", Type: "select", Category: &modelCategory, CurrentValue: "fixture-model",
		Options: v2.SessionConfigSelectOptions{Ungrouped: &choices},
	}}}
	setup := func(method string, servers []v2.McpServer) error {
		name := ""
		if len(servers) != 0 {
			if len(servers) != 1 || servers[0].Stdio == nil {
				return acp.NewInvalidParams("expected only the declared local MCP server")
			}
			name = servers[0].Stdio.Name
		}
		if err := record(method + ":" + name); err != nil {
			return err
		}
		if name == "peer_rejects" {
			return acp.NewInvalidParams("Agent rejected this MCP declaration")
		}
		return nil
	}
	peer.OnNew = func(req v2.NewSessionRequest) (v2.NewSessionResponse, error) {
		if req.SystemPrompt != nil {
			return v2.NewSessionResponse{}, acp.NewInvalidParams("external prompt authority")
		}
		return v2.NewSessionResponse{SessionId: v2.SessionId(peer.SessionID), ConfigOptions: options}, setup("new", req.McpServers)
	}
	peer.OnResume = func(req v2.ResumeSessionRequest) (v2.ResumeSessionResponse, error) {
		return v2.ResumeSessionResponse{ConfigOptions: options}, setup("resume", req.McpServers)
	}
	peer.OnPrompt = func(ctx context.Context, req v2.PromptRequest, activity, message string) (v2.PromptResponse, error) {
		text := req.Prompt[len(req.Prompt)-1].Text.Text
		if err := record("prompt:" + text); err != nil {
			return v2.PromptResponse{}, err
		}
		if text == "reject" {
			return v2.PromptResponse{}, acp.NewInvalidParams("fixture rejection")
		}
		if text == "missing-id" {
			return v2.PromptResponse{}, nil
		}
		if err := peer.State(ctx, req.SessionId, activity, "running", ""); err != nil {
			return v2.PromptResponse{}, err
		}
		if err := peer.Echo(ctx, req.SessionId, message, text); err != nil {
			return v2.PromptResponse{}, err
		}
		resp := v2.PromptResponse{MessageId: v2.MessageId(message)}
		if text != "hold" {
			return resp, peer.State(ctx, req.SessionId, activity, "idle", "end_turn")
		}
		// Keep the Activity running after returning its insertion receipt.
		// Resolving this fixture permission, not a timer, releases settlement.
		go func(ctx context.Context) {
			_, err := peer.Permission(ctx, req.SessionId)
			if err == nil {
				_ = peer.State(ctx, req.SessionId, activity, "idle", "end_turn")
			}
		}(context.WithoutCancel(ctx))
		return resp, nil
	}
	conn, err := peer.Serve(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}
	<-conn.Done()
	return nil
}
