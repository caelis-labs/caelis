package kernel

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	localruntime "github.com/caelis-labs/caelis/agent-sdk/runtime"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	acpcontroller "github.com/caelis-labs/caelis/internal/acpagentbridge/controller"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/acpbridge"
	"github.com/caelis-labs/caelis/internal/acptest/jsonrpc"
	"github.com/caelis-labs/caelis/internal/controlplane"
)

func TestACPControllerPromptStop(t *testing.T) {
	for _, tc := range []struct {
		peer, state, stop, diagnostic string
		code                          errorcode.Code
	}{
		{"end_turn", "completed", "end_turn", "", ""},
		{"cancelled", "interrupted", "cancelled", "external agent", errorcode.Interrupted},
		{"silent", "interrupted", "cancelled", "external agent", errorcode.Interrupted},
		{"max_tokens", "failed", "max_tokens", "token limit", errorcode.ResourceExhausted},
		{"max_turn_requests", "failed", "max_turn_requests", "request limit", errorcode.ResourceExhausted},
		{"refusal", "failed", "refusal", "declined", errorcode.FailedPrecondition},
		{"missing", "unknown_outcome", "missing", "no stop reason", errorcode.UnknownOutcome},
		{"empty", "unknown_outcome", "missing", "no stop reason", errorcode.UnknownOutcome},
		{"private-extension", "unknown_outcome", "unknown", "unrecognized", errorcode.UnknownOutcome},
	} {
		t.Run(tc.peer, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			store := sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir()})
			active, err := store.StartSession(ctx, session.StartSessionRequest{
				AppName: "caelis", UserID: "test", PreferredSessionID: "acp-stop",
				Workspace: session.WorkspaceRef{Key: "workspace", CWD: t.TempDir()},
			})
			if err != nil {
				t.Fatal(err)
			}
			registry, err := subagent.NewRegistry([]subagent.AgentConfig{{
				Name: "external", Command: os.Args[0], StableACP: true,
				Args: []string{"-test.run=^TestACPStopPeerProcess$", "--"},
				Env:  map[string]string{"CAELIS_TEST_ACP_STOP": tc.peer},
			}})
			if err != nil {
				t.Fatal(err)
			}
			manager, err := acpcontroller.NewManager(acpcontroller.Config{Registry: registry})
			if err != nil {
				t.Fatal(err)
			}
			binding, err := manager.Activate(ctx, controller.HandoffRequest{SessionRef: active.SessionRef, Session: active, Agent: "external"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := manager.Deactivate(context.Background(), active.SessionRef); err != nil {
					t.Error(err)
				}
			}()
			active, err = store.BindController(ctx, session.BindControllerRequest{SessionRef: active.SessionRef, Binding: binding})
			if err != nil {
				t.Fatal(err)
			}
			router, err := controlplane.NewContextRouter(store)
			if err != nil {
				t.Fatal(err)
			}
			recovery, err := controlplane.NewCoordinator(controlplane.CoordinatorConfig{Sessions: store, Controllers: manager, Context: router, FenceOwnerID: "host"})
			if err != nil {
				t.Fatal(err)
			}
			core, err := localruntime.New(localruntime.Config{
				Sessions: store, AgentFactory: chat.Factory{}, Controllers: manager,
				ControllerContextRouter: router, ControllerRecovery: recovery,
				ControllerEventForwarder: acpbridge.NewControllerForwarder(store),
			})
			if err != nil {
				t.Fatal(err)
			}
			gw, err := New(Config{Sessions: store, Runtime: core, Resolver: &recordingControllerResolver{}})
			if err != nil {
				t.Fatal(err)
			}
			var terminals []eventstream.Envelope
			chunks := 0
			observer := TurnEventObserverFunc(func(_ context.Context, env eventstream.Envelope) error {
				if eventstream.IsTurnTerminalLifecycle(env) {
					terminals = append(terminals, env)
				}
				if eventstream.UpdateType(env.Update) == eventstream.UpdateAgentMessage {
					chunks++
				}
				if env.Kind == eventstream.KindError {
					t.Errorf("unexpected error before terminal: %v", env.Error)
				}
				return nil
			})
			result, err := gw.BeginTurn(ctx, BeginTurnRequest{SessionRef: active.SessionRef, Input: "fixture", Surface: "cli-tui", Observer: observer})
			if err != nil {
				t.Fatal(err)
			}
			if err := result.Handle.WaitCompletion(ctx); err != nil {
				t.Fatal(err)
			}
			wantChunks := 1
			if tc.peer == "silent" {
				wantChunks = 0
			}
			if len(terminals) != 1 || chunks != wantChunks {
				t.Fatalf("terminals=%+v chunks=%d", terminals, chunks)
			}
			terminal := terminals[0]
			l := terminal.Lifecycle
			if l.State != tc.state || l.StopReason != tc.stop || terminal.ErrorCode != tc.code || !strings.Contains(l.Reason, tc.diagnostic) || strings.Contains(l.Reason, "private-extension") {
				t.Fatalf("terminal=%+v code=%s", l, terminal.ErrorCode)
			}
			events, err := store.Events(ctx, session.EventsRequest{SessionRef: active.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			answers := 0
			for _, event := range events {
				if session.EventText(event) == "partial" {
					answers++
				}
			}
			if (tc.state == "completed" && answers != 1) || (tc.state != "completed" && answers != 0) {
				t.Fatalf("canonical answers=%d for %s", answers, tc.state)
			}
		})
	}
}

func TestACPStopPeerProcess(t *testing.T) {
	reason := os.Getenv("CAELIS_TEST_ACP_STOP")
	if reason == "" {
		return
	}
	conn := jsonrpc.New(os.Stdin, os.Stdout)
	_ = conn.Serve(t.Context(), func(_ context.Context, msg jsonrpc.Message) (any, *jsonrpc.RPCError) {
		switch msg.Method {
		case client.MethodInitialize:
			return map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}, nil
		case client.MethodSessionNew:
			return map[string]any{"sessionId": "peer"}, nil
		case client.MethodSessionPrompt:
			if reason == "silent" {
				return map[string]string{"stopReason": "cancelled"}, nil
			}
			if err := conn.Notify("session/update", map[string]any{
				"sessionId": "peer",
				"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "partial"}},
			}); err != nil {
				return nil, &jsonrpc.RPCError{Code: -32603, Message: err.Error()}
			}
			switch reason {
			case "missing":
				return map[string]string{}, nil
			case "empty":
				return map[string]string{"stopReason": ""}, nil
			default:
				return map[string]string{"stopReason": reason}, nil
			}
		default:
			return nil, &jsonrpc.RPCError{Code: -32601, Message: "method not found"}
		}
	}, nil)
	os.Exit(0)
}
