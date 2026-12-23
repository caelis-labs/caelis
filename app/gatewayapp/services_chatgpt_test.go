package gatewayapp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
)

func TestAuthenticateModelProviderUsesStoredChatGPTCredential(t *testing.T) {
	now := time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC)
	credentialPath := chatgptauth.DefaultCredentialPath(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(credentialPath), 0o700); err != nil {
		t.Fatal(err)
	}
	credentials := fmt.Sprintf(
		"{\"version\":1,\"host_id\":\"host\",\"scope\":\"chatgpt.tokens.use.direct\",\"client_id\":\"issued\",\"refresh_token\":\"refresh\",\"account_id\":\"account\",\"access_token\":\"access\",\"expires_at\":%d}\n",
		now.Add(time.Hour).Unix(),
	)
	if err := os.WriteFile(credentialPath, []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := chatgptauth.NewManager(chatgptauth.Options{
		CredentialPath: credentialPath,
		Clock:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	err = (&controlCommandBackend{composition: &runtimeComposition{authorities: runtimeHostAuthorities{chatGPTAuth: manager}}}).authenticateModelProvider(context.Background(), modelconfig.AuthenticateRequest{
		Provider: "chatgpt",
	})
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
}

func TestLastChatGPTDisconnectSignsOut(t *testing.T) {
	stack, _ := newLocalStateTestStack(t)
	defer stack.Close()
	var revocations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"revocation_endpoint":"http://%s/revoke"}`, r.Host)
		case "/revoke":
			revocations.Add(1)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	path := chatgptauth.DefaultCredentialPath(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"host_id":"host","scope":"chatgpt.tokens.use.direct","client_id":"issued","refresh_token":"refresh","account_id":"subject"}`), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := chatgptauth.NewManager(chatgptauth.Options{Issuer: server.URL, CredentialPath: path})
	if err != nil {
		t.Fatal(err)
	}
	stack.composition.authorities.chatGPTAuth = manager
	configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{Provider: "chatgpt", Models: []modelconfig.ModelSelection{{Name: "gpt-6-luna"}, {Name: "gpt-6.3-astra"}}}, modelconfig.ConnectOptions{Authenticate: func(context.Context, modelconfig.AuthenticateRequest) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stack.connectTestModels(configs); err != nil {
		t.Fatal(err)
	}
	for i, c := range configs {
		result, err := stack.commandBackend.deleteHostModelAtRevision(t.Context(), c.ID, nil)
		if err != nil || result.Warning != nil {
			t.Fatalf("delete: %v %v", err, result.Warning)
		}
		if manager.HasCredentials(t.Context()) != (i == 0) || int(revocations.Load()) != i {
			t.Fatalf("incorrect sign-out after deletion %d", i)
		}
	}
}
