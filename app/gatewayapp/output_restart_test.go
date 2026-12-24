package gatewayapp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/acptest/draftpeer"
	"github.com/caelis-labs/caelis/internal/controlassembly"
)

// Use separate Host processes and real Store keys. The only ACP endpoint is
// the fixture below. Loading it again would append a second launch receipt.
func TestHostChildDisplayRestart(t *testing.T) {
	const mode = "CAELIS_TEST_DISPLAY_PHASE"
	if os.Getenv(mode) == "" {
		root := t.TempDir()
		store := filepath.Join(root, "store")
		legacy := filepath.Join(controlStoreRoot(store), "spool", "v1", "untouched")
		if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacy, []byte("legacy"), 0600); err != nil {
			t.Fatal(err)
		}
		var key []byte
		for _, phase := range []string{"produce", "recover", "detach"} {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostChildDisplayRestart$", "-test.v")
			cmd.Env = append(os.Environ(), mode+"="+phase, "CAELIS_TEST_DISPLAY_ROOT="+root, "HOME="+root)
			output, err := cmd.CombinedOutput()
			cancel()
			if err != nil {
				t.Fatalf("%s: %v\n%s", phase, err, output)
			}
			if launches, err := os.ReadFile(filepath.Join(root, "launches")); err != nil || string(launches) != "started\n" {
				t.Fatal(phase, "unexpected ACP launches", string(launches), err)
			}
			path := filepath.Join(controlStoreRoot(store), controlClientCursorSecretFile)
			secret, err := os.ReadFile(path)
			if err != nil || len(secret) != 32 || key != nil && !bytes.Equal(secret, key) {
				t.Fatal("Host secret changed", err)
			}
			key = secret
			st, err := os.Stat(path)
			if err != nil || st.Mode().Perm()&0077 != 0 {
				t.Fatal("insecure secret", err)
			}
			files, err := filepath.Glob(filepath.Join(controlStoreRoot(store), "child-display-v1", "*.view"))
			if err != nil || phase != "detach" && len(files) != 1 || phase == "detach" && len(files) != 0 {
				t.Fatal(phase, len(files), err)
			}
			if data, err := os.ReadFile(legacy); err != nil || string(data) != "legacy" {
				t.Fatal("legacy cache changed", err)
			}
		}
		return
	}
	root := os.Getenv("CAELIS_TEST_DISPLAY_ROOT")
	if root == "" {
		t.Fatal("missing fixture directory")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	agents := []controlassembly.AgentConfig{{Name: "fixture", Command: os.Args[0], Args: []string{"-test.run=^TestDisplayPeer$", "--"}, Env: map[string]string{"CAELIS_TEST_PEER_LAUNCHES": filepath.Join(root, "launches")}}}
	stack, err := newGatewayAppTestStack(t, Config{Assembly: controlassembly.ResolvedAssembly{Agents: agents}, AppName: "caelis", UserID: "owner", WorkspaceKey: root, WorkspaceCWD: root, StoreDir: filepath.Join(root, "store")})
	if err != nil {
		t.Fatal(err)
	}
	const parent = "display-parent"
	const id = "display-task"
	a := stack.composition.authorities
	switch os.Getenv(mode) {
	case "produce":
		active, err := startGatewayAppTestSession(ctx, stack, parent)
		if err != nil {
			t.Fatal(err)
		}
		entry := &task.Entry{TaskID: id, Session: active.SessionRef, Handle: "helper", Kind: task.KindSubagent, State: task.StateRunning, Running: true, Spec: map[string]any{"target": task.AgentTarget("fixture"), "agent_id": id}, Metadata: map[string]any{"session_id": "external-session", "child_activity_id": "activity", "parent_call": "call"}}
		if err := a.taskStore.Upsert(ctx, entry); err != nil {
			t.Fatal(err)
		}
		observer := a.taskOutput.BindTaskOutput(ctx, task.OutputBinding{SessionID: parent, TaskID: id, ActivityID: "activity", Kind: task.KindSubagent, StartsAtTaskOrigin: true})
		registry, err := subagent.NewRegistry(agents)
		if err != nil {
			t.Fatal(err)
		}
		runner, err := subagent.NewRunner(subagent.RunnerConfig{Registry: registry})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = runner.Quiesce(context.Background()) }()
		done := make(displayCompletion, 1)
		anchor, _, err := runner.Spawn(ctx, task.SpawnContext{TaskID: id, ActivityID: "activity", SessionRef: active.SessionRef, Session: active, CWD: root, Output: observer, Completion: done}, task.DelegationRequest{Agent: "fixture", Prompt: "fixture input"})
		if err != nil || anchor.SessionID != "external-session" {
			t.Fatal(anchor, err)
		}
		select {
		case result := <-done:
			if result.State != task.StateCompleted {
				t.Fatal(result)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		entry.State, entry.Running = task.StateCompleted, false
		if err := a.taskStore.Upsert(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if err := runner.Quiesce(ctx); err != nil {
			t.Fatal(err)
		}
	case "recover":
		result, err := stack.taskStreams.Events(ctx, taskstream.Principal{ID: "owner"}, taskstream.ReadRequest{SessionID: parent, TaskID: id})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(result)
		if err != nil || !bytes.Contains(raw, []byte("cached external answer")) || !bytes.Contains(raw, []byte("Partial cached history")) || bytes.Contains(raw, []byte("fixture input")) || !bytes.Contains(raw, []byte("partial_history")) {
			t.Fatalf("missing partial history: %s %v", raw, err)
		}
		stack.sessionRuntimes.mu.RLock()
		activated := stack.sessionRuntimes.sessions[parent] != nil
		stack.sessionRuntimes.mu.RUnlock()
		if activated {
			t.Fatal("activated Runtime during display replay")
		}
	case "detach":
		stack.composition.releaseControlTaskOutput(ctx, task.Ref{SessionID: parent, TaskID: id})
	}
	if err := stack.Close(); err != nil {
		t.Fatal(err)
	}
}

type displayCompletion chan task.DelegationResult

func (c displayCompletion) PublishSubagentCompletion(result task.DelegationResult) { c <- result }

func TestDisplayPeer(t *testing.T) {
	file := os.Getenv("CAELIS_TEST_PEER_LAUNCHES")
	if file == "" {
		return
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(1)
	}
	if _, err := f.WriteString("started\n"); err != nil || f.Close() != nil {
		os.Exit(1)
	}
	peer := &draftpeer.Peer{SessionID: "external-session"}
	peer.OnPrompt = func(ctx context.Context, req v2.PromptRequest, activity, message string) (v2.PromptResponse, error) {
		if err := peer.State(ctx, req.SessionId, activity, "running", ""); err != nil {
			return v2.PromptResponse{}, err
		}
		if err := peer.Echo(ctx, req.SessionId, message, "fixture input"); err != nil {
			return v2.PromptResponse{}, err
		}
		if err := peer.Update(ctx, req.SessionId, map[string]any{"sessionUpdate": "agent_message", "messageId": "reply", "content": []any{map[string]any{"type": "text", "text": "cached external answer"}}}); err != nil {
			return v2.PromptResponse{}, err
		}
		return v2.PromptResponse{MessageId: v2.MessageId(message)}, peer.State(ctx, req.SessionId, activity, "idle", "end_turn")
	}
	conn, err := peer.Serve(os.Stdin, os.Stdout)
	if err != nil {
		os.Exit(1)
	}
	<-conn.Done()
	os.Exit(0)
}
