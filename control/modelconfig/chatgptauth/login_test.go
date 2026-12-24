package chatgptauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/modelconfig"
)

var hostURN = regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func checkRandomParameter(t *testing.T, value string) {
	t.Helper()
	if b, err := base64.RawURLEncoding.Strict().DecodeString(value); err != nil || len(b) != 32 || len(value) != 43 {
		t.Error("expected 32 unpadded base64url bytes")
	}
}

func TestRegistrationRenewalAndSignOut(t *testing.T) {
	t.Run("direct", func(t *testing.T) { checkRegistrationLifecycle(t, false) })
	t.Run("recover expired code and unavailable JWKS", func(t *testing.T) { checkRegistrationLifecycle(t, true) })
}

func checkRegistrationLifecycle(t *testing.T, recoverFailures bool) {
	ctx := t.Context()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	var auth url.Values
	var issuer string
	var renewals, revocations, exchanges atomic.Int32
	path := DefaultCredentialPath(t.TempDir())
	var failJWKS, replaceRegistration atomic.Bool
	var subject = "subject"
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			if replaceRegistration.Swap(false) {
				if err := writeStoredCredentials(path, storedCredentials{HostID: "replacement", ClientID: "other"}); err != nil {
					t.Error(err)
				}
			}
			if failJWKS.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"keys":[{"kid":"fixture","kty":"RSA","n":%q,"e":"AQAB"}]}`, encode(key.N.Bytes()))
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"revocation_endpoint":%q}`, issuer+"/revoke")
		case "/revoke":
			if r.FormValue("token") != "rotated" || r.FormValue("client_id") != "issued" || r.FormValue("token_type_hint") != "refresh_token" {
				t.Error("invalid revocation")
			}
			revocations.Add(1)
		case "/api/accounts/oauth/token":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.FormValue("client_id") != "issued" || r.FormValue("resource") != "https://api.openai.com/v1" {
				t.Error("invalid client or resource")
			}
			refresh := r.FormValue("grant_type") == "refresh_token"
			if refresh {
				if r.FormValue("refresh_token") != "initial" || r.FormValue("scope") != "" {
					t.Error("bad refresh request")
				}
				renewals.Add(1)
				if !recoverFailures {
					fmt.Fprint(w, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
					return
				}
			} else if recoverFailures && exchanges.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			if !refresh {
				checkRandomParameter(t, r.FormValue("code_verifier"))
				if r.FormValue("grant_type") != "authorization_code" || len(r.PostForm) != 6 {
					t.Error("invalid authorization grant")
				}
			}
			digest := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if !refresh && (encode(digest[:]) != auth.Get("code_challenge") || r.FormValue("redirect_uri") != auth.Get("redirect_uri") || r.FormValue("code") != "code") {
				t.Error("bad exchange")
			}
			claims, _ := json.Marshal(map[string]any{"iss": issuer, "aud": "issued", "sub": subject, "exp": time.Now().Add(time.Hour).Unix(), "nonce": auth.Get("nonce")})
			data := encode([]byte(`{"alg":"RS256","kid":"fixture"}`)) + "." + encode(claims)
			hash := sha256.Sum256([]byte(data))
			sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
			if err != nil {
				t.Error(err)
				return
			}
			tokens := tokenResponse{AccessToken: "first", RefreshToken: "initial", IDToken: data + "." + encode(sig), Scope: oauthScope, ExpiresIn: 3600}
			if refresh {
				tokens.AccessToken, tokens.RefreshToken = "new", "rotated"
			}
			_ = json.NewEncoder(w).Encode(tokens)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer server.Close()
	issuer = server.URL
	var host string
	wantSuccess := !recoverFailures
	opts := Options{Issuer: issuer, CredentialPath: path, Headless: func() bool { return false }, BrowserOpener: func(target string) error {
		u, err := url.Parse(target)
		if err != nil {
			return err
		}
		mu.Lock()
		q := u.Query()
		if u.Path != "/api/accounts/authorize" || q.Get("resource") != resource || q.Get("nonce") == "" || q.Get("nonce") == auth.Get("nonce") || q.Get("state") == "" || q.Get("code_challenge_method") != "S256" || !hasPermission(q.Get("scope")) {
			t.Fatal("invalid authorization request")
		}
		if auth != nil && (q.Get("state") == auth.Get("state") || q.Get("code_challenge") == auth.Get("code_challenge")) {
			t.Error("authorization reused state or PKCE challenge")
		}
		auth = q
		mu.Unlock()
		callback := q.Get("redirect_uri")
		if !strings.HasPrefix(callback, "http://127.0.0.1:") || !strings.HasSuffix(callback, "/auth/callback") {
			t.Fatal("invalid callback")
		}
		callback += "?code=code&state=" + q.Get("state")
		if host == "" {
			host = q.Get("ext_agent_host_id")
			if !hostURN.MatchString(host) {
				t.Fatalf("expected UUIDv4 URN, got %q", host)
			}
			if q.Get("client_id") != "dynamic_agent_client" || q.Get("agent_name_hint") != "Caelis" {
				t.Fatal("bad first registration")
			}
			callback += "&client_id=issued&iss=" + url.QueryEscape(issuer)
		} else if q.Get("client_id") != "issued" || q.Has("agent_name_hint") || q.Get("ext_agent_host_id") != host {
			t.Fatal("registration not reused")
		}
		resp, err := http.Get(callback)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || (resp.StatusCode == 200) != wantSuccess || strings.Contains(string(body), "Signed in to ChatGPT") != wantSuccess {
			t.Errorf("callback status=%d, want success=%v, read=%v", resp.StatusCode, wantSuccess, err)
		}
		return nil
	}}
	manager, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	login := LoginOptions{OpenBrowser: true, CallbackTimeout: 5 * time.Second}
	if recoverFailures {
		if err := ensureCredentialDirectory(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if err = manager.EnsureAuthenticated(ctx, login); !errors.Is(err, ErrReauthenticationRequired) {
			t.Fatalf("expired first code: %v", err)
		}
		pending, err := readStoredCredentials(path)
		if err != nil || pending.ClientID != "issued" || pending.AccountID != "" || pending != pending.registration() {
			t.Fatalf("expected only the issued registration after invalid_grant: %v", err)
		}
	}
	wantSuccess = true
	if err = manager.EnsureAuthenticated(ctx, login); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("insecure credentials: %v", info)
	}
	saved, err := readStoredCredentials(path)
	if err != nil || saved.ClientID != "issued" || saved.AccountID != "subject" || !saved.valid() {
		t.Fatal("credentials not persisted")
	}
	if _, err = manager.verifyID(ctx, server.Client(), saved.IDToken, "issued", "wrong"); err == nil {
		t.Fatal("nonce mismatch accepted")
	}
	if _, err = manager.verifyID(ctx, server.Client(), saved.IDToken+"x", "issued", ""); err == nil {
		t.Fatal("bad signature accepted")
	}
	saved.ExpiresAt = 1
	if err = writeStoredCredentials(path, saved); err != nil {
		t.Fatal(err)
	}
	if recoverFailures {
		// The old token is consumed before the issuer becomes unavailable. Even
		// after a restart, only the identity check may be retried.
		failJWKS.Store(true)
		if _, err := manager.accessToken(ctx, nil); err == nil || manager.HasCredentials(ctx) {
			t.Fatal("unverified replacement became usable")
		}
		rotated, err := readStoredCredentials(path)
		if err != nil || !rotated.PendingIdentity || rotated.RefreshToken != "rotated" || accessCredentialsFromStored(rotated).token != "" {
			t.Fatalf("lost or activated an unverified rotation: %v", err)
		}
	}
	other, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, m := range []*Manager{manager, other} {
		wg.Go(func() {
			access, err := m.accessToken(ctx, nil)
			if err != nil || access.token != "new" {
				t.Errorf("refresh failed: %v", err)
			}
		})
	}
	wg.Wait()
	if renewals.Load() != 1 || !other.HasCredentials(ctx) {
		t.Fatal("rotation did not recover through a single refresh")
	}
	if err = manager.SignOut(ctx); err != nil || revocations.Load() != 1 || other.HasCredentials(ctx) {
		t.Fatalf("logout: %v", err)
	}
	mu.Lock()
	wantSuccess = false
	subject = "wrong"
	mu.Unlock()
	if err = manager.EnsureAuthenticated(ctx, login); err == nil || manager.HasCredentials(ctx) {
		t.Fatal("identity substitution accepted")
	}
	mu.Lock()
	subject = "subject"
	mu.Unlock()
	wantSuccess = true
	if err = other.EnsureAuthenticated(ctx, login); err != nil {
		t.Fatal(err)
	}
	// A verified token still cannot win a concurrent registration change.
	if err := writeStoredCredentials(path, saved.registration()); err != nil {
		t.Fatal(err)
	}
	replaceRegistration.Store(true)
	wantSuccess = false
	if err = manager.EnsureAuthenticated(ctx, login); err == nil || errors.Is(err, ErrPreparation) {
		t.Fatalf("expected post-exchange failure: %v", err)
	}
	if got, err := readStoredCredentials(path); err != nil || got.HostID != "replacement" {
		t.Fatal("lost newer registration")
	}
}

func TestRejectInvalidGrantAndCallback(t *testing.T) {
	var s storedCredentials
	if s.install(tokenResponse{AccessToken: "test", RefreshToken: "test", ExpiresIn: 3600, Scope: "openid"}, time.Now()) == nil {
		t.Fatal("missing direct grant")
	}
	for _, query := range []string{"state=wrong&code=abc", "state=ok&error=access_denied&code=abc", "state=ok", "state=ok&code=c&iss=wrong", "state=ok&code=c&iss=", "state=ok&code=c&iss=https://auth.openai.com&iss=wrong"} {
		if parseCallback(httptest.NewRequest("GET", "/?"+query, nil), "ok", DefaultIssuer).err == nil {
			t.Fatal(query)
		}
	}
	for _, url := range []string{"https://chatgpt.com/backend-api/codex", "https://api.openai.com/v1/files", "http://api.openai.com/v1/models", "https://api.openai.com:8443/v1/models"} {
		if allowedChatGPTRequest(httptest.NewRequest("GET", url, nil)) {
			t.Fatal(url)
		}
	}
}

type testAPITransport func(*http.Request) (*http.Response, error)

func (f testAPITransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAuthenticatedTransportRefreshesOnceAndRetiresRevokedGrant(t *testing.T) {
	path := DefaultCredentialPath(t.TempDir())
	saved := storedCredentials{Version: 1, HostID: "host", ClientID: "issued", AccountID: "account", RefreshToken: "refresh", Scope: oauthScope, AccessToken: "old", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	if err := writeStoredCredentials(path, saved); err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/accounts/oauth/token" || r.FormValue("client_id") != "issued" {
			t.Error("wrong renewal endpoint")
		}
		if refreshes.Add(1) == 1 {
			fmt.Fprint(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`)
			return
		}
		if r.FormValue("refresh_token") != "rotated" {
			t.Error("lost token rotation")
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"code":"refresh_token_invalidated"}}`)
	}))
	defer issuer.Close()
	manager, err := NewManager(Options{CredentialPath: path, Issuer: issuer.URL})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	client, err := manager.AuthenticatedClient(&http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		calls++
		want := "Bearer old"
		if calls == 2 {
			want = "Bearer fresh"
		}
		data, err := io.ReadAll(r.Body)
		r.Body.Close()
		if r.Header.Get("Authorization") != want || err != nil || string(data) != "payload" {
			t.Error("incorrect replay")
		}
		return &http.Response{StatusCode: 401, Body: http.NoBody}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Post(resource+"/responses", "application/json", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || calls != 2 || refreshes.Load() != 1 {
		t.Fatal("unexpected retries")
	}
	resp, err = client.Get(resource + "/models")
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrReauthenticationRequired) {
		t.Fatalf("revoked grant: %v", err)
	}
	after, err := readStoredCredentials(path)
	if err != nil || after != saved.registration() || calls != 2 {
		t.Fatal("revocation must preserve only registration")
	}
}

func TestChatGPTCancelBeforeOpeningBrowser(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = modelconfig.WithAuthProgress(ctx, func(progress modelconfig.AuthProgress) {
		if progress.Phase == modelconfig.AuthProgressOpeningBrowser {
			cancel()
		}
	})
	opened := false
	manager, err := NewManager(Options{
		CredentialPath: DefaultCredentialPath(t.TempDir()),
		Headless:       func() bool { return false },
		BrowserOpener:  func(string) error { opened = true; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureAuthenticated(ctx, LoginOptions{OpenBrowser: true, CallbackTimeout: time.Second}); !errors.Is(err, context.Canceled) || opened {
		t.Fatalf("browser opened=%v after cancellation, err=%v", opened, err)
	}
}
