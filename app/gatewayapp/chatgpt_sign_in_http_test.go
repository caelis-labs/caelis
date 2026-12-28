package gatewayapp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/app/gatewayapp"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
	"github.com/caelis-labs/caelis/internal/controlprompt/appserveradapter"
	"github.com/caelis-labs/caelis/internal/controlprompt/connectwizard"
	"github.com/caelis-labs/caelis/internal/testenv"
)

func TestChatGPTSignInHTTP(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	store, workspace := t.TempDir(), t.TempDir()
	host := startApplicationHTTPHost(t, store, workspace, &applicationHTTPModel{})
	defer host.close(t)
	c := host.host
	session, err := c.CreateSession(t.Context(), appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "picker"}, CWD: workspace})
	if err != nil || session.SessionID == "" {
		t.Fatalf("create Session: %v", err)
	}
	adapter, err := appserveradapter.NewAppServerAdapter(appserveradapter.AppServerAdapterConfig{
		SessionID: session.SessionID, WorkspaceDir: workspace, Surface: "cli-tui", Sessions: c, Participants: c,
		SubagentInputs: c, Status: c, Configuration: c, Agents: c, Completion: c, Plugins: c,
	})
	if err != nil {
		t.Fatal(err)
	}
	revision, err := host.stack.ControlStatus().ConfigurationRevision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	state := (connectwizard.ConnectWizardState{Provider: "chatgpt"}).EncodeCompletionState()
	deny := func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := u.Query()
		callback := q.Get("redirect_uri")
		if !strings.HasPrefix(callback, "http://127.0.0.1:") || q.Get("state") == "" {
			return errors.New("missing loopback callback or state")
		}
		res, err := http.Get(callback + "?state=" + url.QueryEscape(q.Get("state")) + "&error=access_denied")
		if err != nil {
			return err
		}
		return res.Body.Close()
	}
	for _, headless := range []bool{false, true} {
		t.Run(fmt.Sprintf("headless=%v", headless), func(t *testing.T) {
			var opened, attempts atomic.Int32
			m, err := chatgptauth.NewManager(chatgptauth.Options{
				CredentialPath: chatgptauth.DefaultCredentialPath(t.TempDir()), Issuer: "https://issuer.invalid",
				Headless:      func() bool { attempts.Add(1); return headless },
				BrowserOpener: func(raw string) error { opened.Add(1); return deny(raw) },
			})
			if err != nil {
				t.Fatal(err)
			}
			gatewayapp.SetChatGPTAuthForTest(host.stack, m)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			manual := false
			ctx = modelconfig.WithAuthProgress(ctx, func(p modelconfig.AuthProgress) {
				if headless && p.Provider == "chatgpt" && p.Phase == modelconfig.AuthProgressWaitingForBrowser {
					manual = true
					if err := deny(p.VerificationURL); err != nil {
						t.Error(err)
					}
				}
			})
			_, err = adapter.CompleteSlashArg(ctx, "connect-models:"+state, "", 20)
			var receipt *appserver.CommandReceiptError
			if !errors.As(err, &receipt) || receipt.Receipt.Outcome != appserver.OutcomeRejected || receipt.Receipt.ErrorCode != errorcode.PermissionDenied {
				t.Fatalf("denial did not reach the picker: %v", err)
			}
			if attempts.Load() != 1 || manual != headless || (headless && opened.Load() != 0) || (!headless && opened.Load() != 1) {
				t.Fatalf("attempts=%d, opened=%d, manual=%t", attempts.Load(), opened.Load(), manual)
			}
		})
	}

	// An existing grant prepares the picker without creating a model, selecting
	// it for the Session or advancing the Host configuration revision.
	path := chatgptauth.DefaultCredentialPath(store)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	saved := fmt.Sprintf(`{"version":1,"host_id":"host","client_id":"issued","account_id":"account","scope":"chatgpt.tokens.use.direct","access_token":"access","refresh_token":"refresh","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	var catalogs atomic.Int32
	m, err := chatgptauth.NewManager(chatgptauth.Options{CredentialPath: path, HTTPClient: &http.Client{Transport: profileFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if catalogs.Add(1) > 1 {
			return nil, errors.New("secret-fixture")
		}
		if req.URL.Path != "/v1/models" || req.Header.Get("Authorization") != "Bearer access" {
			return nil, errors.New("unexpected account request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"visibility":"list","slug":"gpt-6-luna"}]}`))}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	gatewayapp.SetChatGPTAuthForTest(host.stack, m)
	rows, err := adapter.CompleteSlashArg(t.Context(), "connect-model:"+state, "", 20)
	if err != nil || len(rows) != 1 || rows[0].Value != "gpt-6-luna" || catalogs.Load() != 1 {
		t.Fatalf("catalog: %+v calls=%d err=%v", rows, catalogs.Load(), err)
	}
	if after, err := host.stack.ControlStatus().ConfigurationRevision(t.Context()); err != nil || after != revision {
		t.Fatalf("picker changed Host revision from %d to %d: %v", revision, after, err)
	}

	if _, err = adapter.CompleteSlashArg(t.Context(), "connect-model:"+state, "", 20); !errors.Is(err, connectwizard.ErrChatGPTModels) || strings.Contains(err.Error(), "secret-fixture") {
		t.Fatal("missing or unsafe catalog failure classification")
	}
	// Run each failure through the picker and ordinary connection. Re-read
	// each receipt with the same operation ID to exercise ledger replay.
	for _, tc := range []struct {
		name, raw string
		kind      appserver.ErrorKind
		outcome   appserver.Outcome
	}{
		{"automatic restart", "{", appserver.ErrorKindChatGPTListener, appserver.OutcomeRejected},
		{"storage", "directory", appserver.ErrorKindChatGPTStorage, appserver.OutcomeRejected},
		{"version", `{"version":2,"host_id":[]}`, appserver.ErrorKindChatGPTVersion, appserver.OutcomeRejected},
		{"listener", `{"version":1,"host_id":"host"}`, appserver.ErrorKindChatGPTListener, appserver.OutcomeRejected},
		{"exchange", strings.Replace(saved, "access_token", "expired_token", 1), "", appserver.OutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "storage" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
				})
			} else if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			auth, err := chatgptauth.NewManager(chatgptauth.Options{CredentialPath: path, Listen: func(string, string) (net.Listener, error) { return nil, errors.New("secret-fixture") }, HTTPClient: &http.Client{Transport: profileFixtureTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("https://secret-fixture")
			})}})
			if err != nil {
				t.Fatal(err)
			}
			gatewayapp.SetChatGPTAuthForTest(host.stack, auth)
			_, err = adapter.CompleteSlashArg(t.Context(), "connect-model:"+state, "", 20)
			var receipt *appserver.CommandReceiptError
			if errors.Is(err, connectwizard.ErrChatGPTModels) || !errors.As(err, &receipt) || receipt.Receipt.Outcome != tc.outcome || receipt.Receipt.ErrorKind != tc.kind || receipt.Receipt.Detail != "" || strings.Contains(err.Error(), "secret-fixture") {
				t.Fatalf("picker diagnosis: %v", err)
			}
			req := appserver.ConnectModelRequest{WriteBase: appserver.WriteBase{OperationID: "direct-" + tc.name, ExpectedRevision: &revision}, Config: appserver.ConnectConfig{Provider: "chatgpt", Model: "gpt-6-luna"}}
			for range 2 {
				result, err := c.ConnectModel(t.Context(), req)
				if err == nil || result.Outcome != tc.outcome || result.ErrorKind != tc.kind || strings.Contains(err.Error()+result.Detail, "secret-fixture") {
					t.Fatalf("direct diagnosis: %+v %v", result, err)
				}
			}
			if tc.name == "exchange" && calls.Load() != 2 {
				t.Fatalf("exchange count %d", calls.Load())
			}
		})
	}
}
