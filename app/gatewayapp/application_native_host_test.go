//go:build darwin || linux || windows

package gatewayapp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func nativeHostSession(t *testing.T, ctx context.Context, host *applicationHTTPHost, cwd string) (*httpclient.Client, string) {
	t.Helper()
	info, err := host.host.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, capability := range []string{sessionprofile.CapabilityNativeExecution, sessionprofile.CapabilityWorkspaceBinding} {
		if !slices.Contains(info.Capabilities, capability) {
			t.Fatalf("native Host does not advertise %s", capability)
		}
	}
	status, err := host.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	connected, err := host.host.ConnectModel(ctx, appserver.ConnectModelRequest{WriteBase: appserver.WriteBase{OperationID: "connect-native", ExpectedRevision: &status.Configuration.Revision}, Config: appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"}})
	if err != nil || connected.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("connect = %+v, %v", connected, err)
	}
	client, _ := connectSessionOwnerHTTP(t, ctx, host, "owner", filepath.Join(filepath.Dir(cwd), "native.credential"))
	profile := sessionprofile.Profile{Version: "native/1", Model: "custom/gpt-4.1", ToolsVersion: "native/1", Execution: "workspace-write", Workspace: sessionprofile.Workspace{CWD: cwd}}
	created, err := client.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-native"}, Profile: profilePointer(profile)})
	if err != nil || created.SessionID == "" {
		t.Fatalf("create = %+v, %v", created, err)
	}
	return client, created.SessionID
}
func nativePrompt(t *testing.T, ctx context.Context, client *httpclient.Client, id, op string) {
	t.Helper()
	result, err := client.Prompt(ctx, appserver.PromptRequest{WriteBase: appserver.WriteBase{SessionID: id, OperationID: op}, Input: "Carry out the selected synthetic operation.", SourceKind: "user"})
	if err != nil || (result.Outcome != appserver.OutcomeCommitted && result.Outcome != appserver.OutcomeAccepted) {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	waitApplicationHTTPIdle(t, ctx, client, id)
	for _, event := range applicationHTTPHistory(t, ctx, client, id) {
		if event.TurnID != result.Target.TurnID {
			continue
		}
		if update, ok := event.Update.(eventstream.ToolCallUpdate); ok && update.Status != nil && *update.Status == "failed" {
			t.Fatalf("native operation %s tool %s failed: %+v", op, update.ToolCallID, update.RawOutput)
		}
	}
}

// TestApplicationNativeHTTPB01B02B10 exercises the public HTTP Host and
// controlled provider with real native sandbox effects. An outer sandbox may
// prohibit native execution, so platform acceptance is explicit opt-in.
func TestApplicationNativeHTTPB01B02B10(t *testing.T) {
	if os.Getenv("CAELIS_TEST_APPLICATION_NATIVE") != "1" {
		t.Skip("set CAELIS_TEST_APPLICATION_NATIVE=1 for native application acceptance")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	root := t.TempDir()
	cwd := filepath.Join(root, "notebook 空 格")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("UNINHERITED_CONTEXT_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	writeAtomicSkill(t, filepath.Join(cwd, ".agents", "skills", "notebook-skill"), "notebook-skill", "NOTEBOOK_SKILL_BODY")
	provider := &nativeModelScript{}
	host := startApplicationHTTPHost(t, filepath.Join(root, "store"), cwd, provider)
	defer host.close(t)
	client, id := nativeHostSession(t, ctx, host, cwd)
	provider.set(nativeModelTool{"Write", `{"path":"MEMORY.md","content":"notebook identity"}`}, nativeModelTool{"Write", `{"path":"2026/01/02/diary.md","content":"daily note"}`}, nativeCommandTool(t, nativeCopyCommand([]string{"MEMORY.md", "2026/01/02/diary.md"}, "command-output.txt")))
	nativePrompt(t, ctx, client, id, "notebook-write")
	for path, want := range map[string]string{"MEMORY.md": "notebook identity", "2026/01/02/diary.md": "daily note", "command-output.txt": "notebook identitydaily note"} {
		got, err := os.ReadFile(filepath.Join(cwd, path))
		if err != nil || string(got) != want {
			t.Fatalf("native %s=%q, %v", path, got, err)
		}
	}
	provider.set(nativeModelTool{"Read", `{"path":"MEMORY.md"}`})
	nativePrompt(t, ctx, client, id, "notebook-reread")
	provider.mu.Lock()
	var reread struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(provider.seen[len(provider.seen)-1], &reread); err != nil {
		provider.mu.Unlock()
		t.Fatal(err)
	}
	last := reread.Messages[len(reread.Messages)-1]
	if last.Role != "tool" || !strings.Contains(fmt.Sprint(last.Content), "notebook identity") {
		provider.mu.Unlock()
		t.Fatal("next Turn did not receive the native Notebook Read result")
	}
	for _, request := range provider.seen {
		if strings.Contains(string(request), "UNINHERITED_CONTEXT_SENTINEL") || !strings.Contains(string(request), "notebook-skill") || strings.Contains(string(request), "NOTEBOOK_SKILL_BODY") {
			provider.mu.Unlock()
			t.Fatal("Notebook request did not isolate workspace instructions and discover Skill metadata")
		}
	}
	provider.mu.Unlock()
	worker := filepath.Join(root, "worker")
	if err := os.Mkdir(worker, 0700); err != nil {
		t.Fatal(err)
	}
	workerProfile := sessionprofile.Profile{Version: "worker/1", Model: "custom/gpt-4.1", ToolsVersion: "worker/1", Execution: "workspace-write", Workspace: sessionprofile.Workspace{CWD: worker}, NativeTools: []string{"Write", "RunCommand", "Task"}}
	workerResult, err := client.CreateSession(ctx, appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-worker"}, Profile: profilePointer(workerProfile)})
	if err != nil || workerResult.SessionID == "" {
		t.Fatalf("worker create = %+v, %v", workerResult, err)
	}
	provider.set(nativeModelTool{"Write", `{"path":"worker.txt","content":"worker-only"}`}, nativeCommandTool(t, nativeCopyCommand([]string{"worker.txt"}, "worker-result.txt")))
	nativePrompt(t, ctx, client, workerResult.SessionID, "worker-independent")
	if data, err := os.ReadFile(filepath.Join(worker, "worker-result.txt")); err != nil || string(data) != "worker-only" {
		t.Fatalf("application worker command = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(worker, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("worker unexpectedly inherited Notebook file: %v", err)
	}
}
