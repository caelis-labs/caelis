package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	configs, err := modelconfig.AssembleConnect(t.Context(), modelconfig.ConnectRequest{Provider: "chatgpt", Models: []modelconfig.ModelSelection{{Name: "gpt-6-luna"}, {Name: "gpt-6.3-astra"}}}, modelconfig.ConnectOptions{ChatGPTModels: func(context.Context) ([]modelconfig.SelectableModel, error) {
		return []modelconfig.SelectableModel{{Name: "gpt-6-luna"}, {Name: "gpt-6.3-astra"}}, nil
	}, Authenticate: func(context.Context, modelconfig.AuthenticateRequest) error { return nil }})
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

func TestChatGPTConnectionModelsNeverStartsLogin(t *testing.T) {
	path := chatgptauth.DefaultCredentialPath(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var requests int
	manager, err := chatgptauth.NewManager(chatgptauth.Options{
		CredentialPath: path, Headless: func() bool { return false },
		BrowserOpener: func(string) error { t.Fatal("catalog started login"); return nil },
		HTTPClient: &http.Client{Transport: gatewayAppRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.Header.Get("Authorization") != "Bearer fixture" || req.URL.String() != "https://api.openai.com/v1/models" {
				t.Fatal("wrong account request")
			}
			code, body := 200, `{"models":[{"visibility":"list","slug":"future","display_name":"New"},{"visibility":"hide","slug":"hidden"},{"visibility":"list","slug":"gpt-6-luna"}]}`
			switch requests {
			case 1:
				code = 403
			case 2:
				body = `{"models":[]}`
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	service := (&runtimeComposition{authorities: runtimeHostAuthorities{chatGPTAuth: manager}}).Models()
	req := modelconfig.ConnectRequest{Provider: "chatgpt"}
	if rows, err := service.ConnectionModels(t.Context(), req); !errors.Is(err, chatgptauth.ErrNoCredentials) || len(rows) > 0 || requests != 0 {
		t.Fatalf("unauthenticated catalog: %+v %v", rows, err)
	}
	if err := os.WriteFile(path, []byte("{secret-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConnectionModels(t.Context(), req); !errors.Is(err, chatgptauth.ErrReauthenticationRequired) || !strings.Contains(err.Error(), "Authentication expired. Please sign in again.") || requests != 0 {
		t.Fatalf("catalog recovery: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("malformed credentials retained")
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"version":1,"host_id":"host","scope":"chatgpt.tokens.use.direct","client_id":"issued","refresh_token":"refresh","account_id":"subject","access_token":"fixture","expires_at":%d}`, time.Now().Add(time.Hour).Unix())), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if rows, err := service.ConnectionModels(t.Context(), req); err == nil || len(rows) > 0 {
			t.Fatalf("unexpected fallback %+v %v", rows, err)
		}
	}
	rows, err := service.ConnectionModels(t.Context(), req)
	if err != nil || len(rows) != 2 || rows[0].Name != "future" || rows[0].DisplayName != "New" || len(rows[0].Defaults.ReasoningLevels) > 0 || rows[1].Name != "gpt-6-luna" || len(rows[1].Defaults.ReasoningLevels) == 0 {
		t.Fatalf("retry %+v %v", rows, err)
	}
}

// SetChatGPTAuthForTest installs an isolated OAuth manager before a Host HTTP test.
func SetChatGPTAuthForTest(stack *Stack, manager *chatgptauth.Manager) {
	stack.composition.authorities.chatGPTAuth = manager
}

func TestChatGPTRetirementAtHostStartup(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	path := chatgptauth.DefaultCredentialPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".retiring", []byte(`{"version":1,"host_id":"host","client_id":"client","account_id":"subject","scope":"chatgpt.tokens.use.direct","refresh_token":"fixture-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	stack, err := newGatewayAppTestStack(t, Config{AppName: "caelis", UserID: "state-test", StoreDir: root, WorkspaceKey: work, WorkspaceCWD: work, ApprovalMode: "auto-review"})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "fixture-secret") || !strings.Contains(string(data), "subject") {
		t.Fatal("startup did not retire grant")
	}
	if _, err := os.Stat(path + ".retiring"); !os.IsNotExist(err) {
		t.Fatal("pending grant left behind")
	}
}
