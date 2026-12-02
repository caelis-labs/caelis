package controller

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/acptest/jsonrpc"
)

func TestACPCommandLoadAndWithdrawal(t *testing.T) {
	for _, scenario := range []string{"load", "failed-load"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := subagent.AgentConfig{Name: "slash-peer", Command: os.Args[0], StableACP: true,
				Args: []string{"-test.run=^TestACPCommandPeerProcess$", "--"},
				Env:  map[string]string{"CAELIS_ACP_SLASH_FIXTURE": scenario},
			}
			registry, err := subagent.NewRegistry([]subagent.AgentConfig{cfg})
			if err != nil {
				t.Fatal(err)
			}
			manager, err := NewManager(Config{Registry: registry})
			if err != nil {
				t.Fatal(err)
			}
			parent := session.Session{SessionRef: session.SessionRef{SessionID: "parent"}, CWD: t.TempDir(),
				Controller: session.ControllerBinding{Kind: session.ControllerKindACP, AgentName: cfg.Name, RemoteSessionID: "announcing-session"},
			}
			binding, err := manager.Activate(t.Context(), controller.HandoffRequest{
				SessionRef: parent.SessionRef, Session: parent, Agent: cfg.Name,
				Context: session.ContextTransfer{Summary: "context for the next ordinary prompt"},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = manager.Deactivate(context.Background(), parent.SessionRef) })
			status, ok, err := manager.ControllerStatus(t.Context(), parent.SessionRef)
			if !ok || err != nil {
				t.Fatalf("status %v %v", ok, err)
			}
			if scenario == "failed-load" {
				if binding.RemoteSessionID != "replacement" || len(status.Commands) != 0 {
					t.Fatalf("failed load retained catalog on %s: %+v", binding.RemoteSessionID, status.Commands)
				}
				return
			}
			if binding.RemoteSessionID != "announcing-session" || len(status.Commands) != 1 || status.Commands[0].Name != "compact" {
				t.Fatalf("restored catalog on %s: %+v", binding.RemoteSessionID, status.Commands)
			}
			parent.Controller = binding
			run := func(id, remote, input string) error {
				turn, err := manager.RunTurn(t.Context(), controller.TurnRequest{
					SessionRef: parent.SessionRef, Session: parent, TurnID: id, ControllerTargetSessionID: remote,
					ContentParts: []model.ContentPart{{Type: model.ContentPartText, Text: input}},
				})
				if err != nil {
					return err
				}
				return turn.WaitCompletion(t.Context())
			}
			if err := run("wrong-remote", "other-session", "/compact"); err == nil {
				t.Fatal("command accepted for a different remote Session")
			}
			if err := run("announced", "announcing-session", "/compact"); err != nil {
				t.Fatal(err)
			}
			status, _, _ = manager.ControllerStatus(t.Context(), parent.SessionRef)
			if len(status.Commands) != 0 {
				t.Fatalf("withdrawn catalog = %+v", status.Commands)
			}
			if err := run("withdrawn", "announcing-session", "/compact"); err == nil {
				t.Fatal("stale advertised command was sent")
			}
			if err := run("ordinary", "", "/test"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestACPCommandPeerProcess(t *testing.T) {
	scenario := os.Getenv("CAELIS_ACP_SLASH_FIXTURE")
	if scenario == "" {
		return
	}
	conn := jsonrpc.New(os.Stdin, os.Stdout)
	prompts := 0
	advertise := func(id string, names ...string) *jsonrpc.RPCError {
		list := make([]map[string]string, 0, len(names))
		for _, name := range names {
			list = append(list, map[string]string{"name": name, "description": name})
		}
		if err := conn.Notify("session/update", map[string]any{"sessionId": id, "update": map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": list}}); err != nil {
			return &jsonrpc.RPCError{Code: -32603, Message: err.Error()}
		}
		return nil
	}
	_ = conn.Serve(t.Context(), func(_ context.Context, msg jsonrpc.Message) (any, *jsonrpc.RPCError) {
		switch msg.Method {
		case client.MethodInitialize:
			return map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}}, nil
		case client.MethodSessionLoad:
			if err := advertise("announcing-session", "compact"); err != nil {
				return nil, err
			}
			if scenario == "failed-load" {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "session missing"}
			}
			return map[string]any{}, nil
		case client.MethodSessionNew:
			return map[string]any{"sessionId": "replacement"}, nil
		case client.MethodSessionPrompt:
			var req struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			if err := json.Unmarshal(msg.Params, &req); err != nil {
				return nil, &jsonrpc.RPCError{Code: -32602, Message: err.Error()}
			}
			prompts++
			switch prompts {
			case 1:
				if req.SessionID != "announcing-session" || len(req.Prompt) != 1 || req.Prompt[0].Text != "/compact" {
					return nil, &jsonrpc.RPCError{Code: -32602, Message: "expected one raw /compact text part on the announcing session"}
				}
				if err := advertise(req.SessionID); err != nil {
					return nil, err
				}
			case 2:
				if len(req.Prompt) < 2 || !strings.Contains(req.Prompt[0].Text, "context for the next ordinary prompt") || req.Prompt[len(req.Prompt)-1].Text != "/test" {
					return nil, &jsonrpc.RPCError{Code: -32602, Message: "expected the ordinary /test prompt and pending context"}
				}
			default:
				return nil, &jsonrpc.RPCError{Code: -32602, Message: "unexpected retry"}
			}
			return map[string]string{"stopReason": "end_turn"}, nil
		default:
			return nil, &jsonrpc.RPCError{Code: -32601, Message: "method not found"}
		}
	}, nil)
	os.Exit(0)
}
