package client

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
)

func TestInitializeRejectsInvalidNegotiation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		result  json.RawMessage
		wantErr string
	}{
		{"unknown version", json.RawMessage(`{"protocolVersion":0}`), "unsupported negotiated protocol version"},
		{"above offer", json.RawMessage(`{"protocolVersion":3}`), "above offer 2"},
		{"malformed v1 fallback", json.RawMessage(`{"protocolVersion":1,"agentCapabilities":"invalid"}`), "cannot unmarshal string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			clientSide, peerSide := net.Pipe()
			defer peerSide.Close()
			var attempts atomic.Int32
			peer, err := acpsdk.NewConnectionWithOptions(func(_ context.Context, method string, _ json.RawMessage) (any, *acpsdk.RequestError) {
				if method != MethodInitialize {
					t.Errorf("unexpected fallback method %q", method)
					return nil, acpsdk.NewMethodNotFound(method)
				}
				attempts.Add(1)
				return tc.result, nil
			}, peerSide, peerSide, acpsdk.ConnectionOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			client, err := NewStreamClient(clientSide, clientSide, Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close(context.Background())
			response, err := client.Initialize(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("initialize returned %v, want %q", err, tc.wantErr)
			}
			if version, calls := client.draft.peer.ProtocolVersion(), attempts.Load(); response.ProtocolVersion != 0 || version != 0 || calls != 1 {
				t.Fatalf("response version %d, committed version %d, initialize calls %d", response.ProtocolVersion, version, calls)
			}
		})
	}
}
