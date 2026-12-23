package chatgptauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func testChatGPTGrant(t *testing.T) (string, storedCredentials) {
	t.Helper()
	path := DefaultCredentialPath(t.TempDir())
	s := storedCredentials{Version: credentialSchemaVersion, HostID: "host", ClientID: "issued", AccountID: "account",
		Scope: oauthScope, AccessToken: "access", RefreshToken: "original", IDToken: "id", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	return path, s
}

func TestSignOutClearsRotatedGrantDespiteCancellation(t *testing.T) {
	path, saved := testChatGPTGrant(t)
	started, release := make(chan struct{}), make(chan struct{})
	m, err := NewManager(Options{CredentialPath: path, Clock: func() time.Time { return time.Unix(saved.ExpiresAt, 0) },
		HTTPClient: &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/accounts/oauth/token" {
				return nil, context.DeadlineExceeded
			}
			close(started)
			<-release
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"renewed","refresh_token":"rotated","expires_in":3600}`))}, nil
		})}})
	if err != nil {
		t.Fatal(err)
	}
	renewed := make(chan error, 1)
	go func() { renewed <- m.EnsureAuthenticated(t.Context(), LoginOptions{}) }()
	select {
	case <-started:
	case err := <-renewed:
		t.Fatalf("refresh did not start: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	signedOut := make(chan error, 1)
	go func() { signedOut <- m.SignOut(ctx) }()
	cancel()
	close(release)
	if err := <-renewed; err != nil {
		t.Fatal(err)
	}
	if err := <-signedOut; err == nil || !strings.Contains(err.Error(), "remote revocation unconfirmed") {
		t.Fatalf("missing revocation warning: %v", err)
	}
	after, err := readStoredCredentials(path)
	if err != nil || after != saved.registration() || m.HasCredentials(t.Context()) {
		t.Fatalf("logout retained the refreshed grant: %v", err)
	}
}

func TestInvalidRotatedIdentityRetiresGrant(t *testing.T) {
	path, s := testChatGPTGrant(t)
	s.PendingIdentity = true
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(Options{CredentialPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.accessToken(t.Context(), nil); !errors.Is(err, ErrReauthenticationRequired) {
		t.Fatalf("invalid ID token accepted: %v", err)
	}
	if after, err := readStoredCredentials(path); err != nil || after != s.registration() {
		t.Fatalf("unverified tokens retained: %v", err)
	}
}

func TestAccessSnapshotCannotConsumeSourceGrant(t *testing.T) {
	source, saved := testChatGPTGrant(t)
	path := DefaultCredentialPath(t.TempDir())
	if err := WriteAccessSnapshot(source, path); err != nil {
		t.Fatal(err)
	}
	s, err := readStoredCredentials(path)
	if err != nil || s.RefreshToken != "" || s.IDToken != "" || s.valid() {
		t.Fatalf("snapshot includes renewable credentials: %v", err)
	}
	now := time.Now()
	m, err := NewManager(Options{CredentialPath: path, Clock: func() time.Time { return now },
		HTTPClient: &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("snapshot used the issuer")
			return nil, errors.New("unexpected request")
		})}})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	client, err := m.AuthenticatedClient(&http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer access" {
			t.Fatal("incorrect snapshot bearer")
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(resource + "/models")
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrNoCredentials) || calls != 1 {
		t.Fatalf("rejected snapshot: calls=%d, err=%v", calls, err)
	}
	now = time.Unix(saved.ExpiresAt, 0)
	// Reload without the in-memory 401 marker to independently exercise expiry.
	m, err = NewManager(Options{CredentialPath: path, Clock: func() time.Time { return now }, HTTPClient: m.httpClient})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.accessToken(t.Context(), nil); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("expired snapshot: %v", err)
	}
	if err := m.SignOut(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after, err := readStoredCredentials(source); err != nil || after != saved {
		t.Fatalf("source changed: %v", err)
	}
}
