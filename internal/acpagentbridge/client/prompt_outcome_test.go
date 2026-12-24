package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
)

func TestPromptOutcomeUsesStandardRPCSemantics(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"success", nil, false},
		{"invalid params", acpsdk.NewInvalidParams(nil), false},
		{"unsupported", acpsdk.NewMethodNotFound("session/prompt"), false},
		{"authentication", acpsdk.NewAuthRequired(nil), false},
		{"overload", acpsdk.NewServerOverloaded(nil), false},
		{"internal", acpsdk.NewInternalError(nil), true},
		{"request cancelled is not turn cancelled", acpsdk.NewRequestCancelled(nil), true},
		{"unknown peer error", &acpsdk.RequestError{Code: -32123, Message: "rejected"}, true},
		{"connection closed", acpsdk.ErrConnectionClosed, true},
		{"cancelled observation", context.Canceled, true},
		{"unclassified", errors.New("failed"), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := PromptOutcomeUnknown(test.err); got != test.unknown {
				t.Fatalf("PromptOutcomeUnknown(%v) = %v", test.err, got)
			}
		})
	}
}

func TestStablePromptAcceptanceUsesPositiveResponse(t *testing.T) {
	for _, tc := range []struct {
		name, stop string
		code       int
		accepted   bool
	}{
		{name: "normal", stop: "end_turn", accepted: true},
		{name: "refusal", stop: "refusal", accepted: true},
		{name: "cancel without proof", stop: "cancelled"},
		{name: "validation rejected", code: -32602},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			defer local.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			client, err := NewStreamClient(local, local, Config{StableACP: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close(ctx) }()
			served := make(chan error, 1)
			go func() {
				scanner := bufio.NewScanner(peer)
				if !scanner.Scan() {
					served <- errors.New("missing prompt")
					return
				}
				var request struct {
					ID     json.RawMessage
					Method string
				}
				if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
					served <- err
					return
				}
				if request.Method != MethodSessionPrompt {
					served <- fmt.Errorf("unexpected method %q", request.Method)
					return
				}
				reply := map[string]any{"jsonrpc": "2.0", "id": request.ID}
				if tc.code != 0 {
					reply["error"] = map[string]any{"code": tc.code, "message": "rejected"}
				} else {
					reply["result"] = PromptResponse{StopReason: tc.stop}
				}
				served <- json.NewEncoder(peer).Encode(reply)
			}()
			released := false
			accepted := 0
			result, err := client.PromptPartsGuarded(ctx, "remote", []json.RawMessage{mustMarshalRaw(TextContent{Type: "text", Text: "input"})}, nil,
				func(context.Context) (func(), error) { return func() { released = true }, nil },
				func() error { accepted++; return nil })
			if e := <-served; e != nil {
				t.Fatal(e)
			}
			if (err != nil) != (tc.code != 0) || result.Accepted != tc.accepted || !released || (accepted == 1) != tc.accepted || accepted > 1 {
				t.Fatalf("acceptance = %+v, callbacks=%d, err=%v, guard released=%t", result, accepted, err, released)
			}
		})
	}
}

func TestUnsupportedMCPTransportRejectedBeforeStableSessionSetup(t *testing.T) {
	for _, server := range []acpsdk.McpServer{
		{Http: &acpsdk.McpServerHttpInline{Name: "http", Type: "http"}},
		{Sse: &acpsdk.McpServerSseInline{Name: "sse", Type: "sse"}},
	} {
		// The missing connection would be accessed by an implementation that
		// tried to submit setup before checking the peer's capabilities.
		client := &Client{cfg: Config{MCPServers: []acpsdk.McpServer{server}}}
		if _, err := client.NewSession(t.Context(), "/workspace", nil); err == nil || !strings.Contains(err.Error(), "peer does not support") {
			t.Fatalf("new transport check: %v", err)
		}
		if _, err := client.ResumeSession(t.Context(), "remote", "/workspace", nil); err == nil || !strings.Contains(err.Error(), "peer does not support") {
			t.Fatalf("resume transport check: %v", err)
		}
	}
}

func TestDraftPromptStopDoesNotExposeExtensions(t *testing.T) {
	for _, reason := range []string{"end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled", "private-extension", ""} {
		call := draftPromptCall{done: make(chan struct{}), messageID: "input", observed: map[string]*PromptResponse{"input": nil}}
		idle := v2.IdleStateUpdate{None: &v2.IdleStateUpdateNone{}}
		want := reason
		if reason != "" {
			idle = v2.IdleUpdate(reason).StateUpdate.StateUpdate.Idle.IdleStateUpdate
		}
		if reason == "private-extension" {
			want = "unknown"
		}
		call.settleObservedMessages(idle)
		if !call.finished || call.err != nil || call.result.StopReason != want {
			t.Fatalf("idle(%q)=%+v err=%v", reason, call.result, call.err)
		}
	}
}
