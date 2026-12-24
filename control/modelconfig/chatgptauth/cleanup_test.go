package chatgptauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/caelis-labs/caelis/platform/filelock"
)

func TestBackgroundCleanup(t *testing.T) {
	for _, raw := range []string{"{secret-fixture", "{}", `{"version":1,"host_id":"host","client_id":"dynamic_agent_client"}`} {
		path, _ := testChatGPTGrant(t)
		m, _ := NewManager(Options{CredentialPath: path, BrowserOpener: func(string) error { t.Fatal("opened browser"); return nil }})
		if !m.HasCredentials(t.Context()) {
			t.Fatal("failed to prime cache")
		}
		m.rejectedAccessToken = "old"
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, resource+"/responses", nil)
		transport := authenticatedTransport{manager: m}
		resp, err := transport.RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, ErrReauthenticationRequired) || err.Error() != "Authentication expired. Please sign in again." {
			t.Fatalf("unsafe diagnosis: %v", err)
		}
		if m.access != (accessCredentials{}) || m.stored != (storedCredentials{}) || m.rejectedAccessToken != "" {
			t.Fatal("retained cached credentials")
		}
		files, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(files) != 1 || files[0].Name() != "auth.json.lock" {
			t.Fatalf("unexpected files: %v %v", files, err)
		}
	}
}

// filelock consults Done only after a failed nonblocking lock attempt.
type lockWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *lockWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCleanupRechecksAfterConcurrentReplacement(t *testing.T) {
	path, s := testChatGPTGrant(t)
	m, _ := NewManager(Options{CredentialPath: path})
	lock, err := filelock.Acquire(t.Context(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := &lockWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	result := make(chan error, 1)
	go func() { _, err := m.accessToken(ctx, nil); result <- err }()
	select {
	case <-ctx.waiting:
	case err := <-result:
		t.Fatalf("did not wait for lock: %v", err)
	}
	s.AccountID = "new"
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil || m.access.accountID != "new" {
		t.Fatalf("replacement not loaded: %v", err)
	}
	if got, err := readStoredCredentials(path); err != nil || got != s {
		t.Fatal("replacement lost")
	}
}

func TestCleanupPreservesProtectedRecords(t *testing.T) {
	for _, kind := range []string{"version", "permissions", "symlink", "pending"} {
		t.Run(kind, func(t *testing.T) {
			if runtime.GOOS == "windows" && (kind == "permissions" || kind == "symlink") {
				t.Skip("Unix file modes")
			}
			path, _ := testChatGPTGrant(t)
			raw := "{"
			if kind == "version" {
				raw = `{"version":2,"host_id":[]}`
			}
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "permissions":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(path, path+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".target", path); err != nil {
					t.Fatal(err)
				}
			case "pending":
				if err := os.WriteFile(path+".retiring", []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			m, _ := NewManager(Options{CredentialPath: path, Headless: func() bool { t.Fatal("attempted login"); return true }})
			if err := m.EnsureAuthenticated(t.Context(), LoginOptions{OpenBrowser: true}); !errors.Is(err, ErrStorage) {
				t.Fatalf("expected storage failure: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != raw {
				t.Fatal("record lost")
			}
			if kind == "pending" {
				if _, err := os.Stat(path + ".retiring"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRefreshDistinguishesTemporaryAndTerminalFailures(t *testing.T) {
	path, s := testChatGPTGrant(t)
	s.ExpiresAt = 1
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	status := 503
	m, _ := NewManager(Options{CredentialPath: path, HTTPClient: &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
	})}})
	if _, err := m.accessToken(t.Context(), nil); err == nil || needsLogin(err) {
		t.Fatalf("transient failure: %v", err)
	}
	if got, err := readStoredCredentials(path); err != nil || got != s {
		t.Fatal("transient failure cleared grant")
	}
	status = 400
	if _, err := m.accessToken(t.Context(), nil); !errors.Is(err, ErrReauthenticationRequired) {
		t.Fatal(err)
	}
	if got, err := readStoredCredentials(path); err != nil || got != s.registration() {
		t.Fatal("expected registration only")
	}
}

func TestIncompleteGrantKeepsBoundRegistration(t *testing.T) {
	path, s := testChatGPTGrant(t)
	s.RefreshToken = ""
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	m, _ := NewManager(Options{CredentialPath: path})
	if _, err := m.accessToken(t.Context(), nil); !errors.Is(err, ErrReauthenticationRequired) {
		t.Fatal(err)
	}
	if got, err := readStoredCredentials(path); err != nil || got != s.registration() {
		t.Fatal("expected registration without unusable tokens")
	}
}
