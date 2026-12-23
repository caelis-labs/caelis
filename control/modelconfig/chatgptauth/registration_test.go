package chatgptauth

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/modelconfig"
)

var legacyHost = base64.RawURLEncoding.EncodeToString(make([]byte, 32))

func TestRegistrationAcrossCancelledSignIns(t *testing.T) {
	for _, state := range []string{"fresh", "legacy", "repaired"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			path := DefaultCredentialPath(root)
			if state == "repaired" {
				if err := ensureCredentialDirectory(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := QuarantineDamaged(t.Context(), root); err != nil {
					t.Fatal(err)
				}
			}
			if state == "legacy" {
				if err := writeStoredCredentials(path, storedCredentials{Version: 1, HostID: legacyHost}); err != nil {
					t.Fatal(err)
				}
			}
			var previous url.Values
			for range 2 {
				m, err := NewManager(Options{CredentialPath: path, Headless: func() bool { return true }})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				var q url.Values
				ctx = modelconfig.WithAuthProgress(ctx, func(p modelconfig.AuthProgress) {
					if p.Phase != modelconfig.AuthProgressWaitingForBrowser {
						return
					}
					cancel()
					u, err := url.Parse(p.VerificationURL)
					if err != nil || u.Scheme != "https" || u.Host != "auth.openai.com" || u.Path != "/api/accounts/authorize" {
						t.Fatal("unexpected authorize endpoint")
					}
					q = u.Query()
					saved, err := readStoredCredentials(path)
					if err != nil || !hostURN.MatchString(saved.HostID) || saved.HostID != q.Get("ext_agent_host_id") {
						t.Fatal("host not persisted before authorization")
					}
				})
				err = m.EnsureAuthenticated(ctx, LoginOptions{OpenBrowser: true, CallbackTimeout: 3 * time.Second})
				cancel()
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if q.Get("client_id") != "dynamic_agent_client" || q.Get("agent_name_hint") != "Caelis" || q.Get("response_type") != "code" || q.Get("scope") != "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct" || q.Get("resource") != "https://api.openai.com/v1" || q.Get("code_challenge_method") != "S256" {
					t.Fatal("unexpected authorization parameters")
				}
				for _, key := range []string{"state", "nonce", "code_challenge"} {
					checkRandomParameter(t, q.Get(key))
					if previous.Get(key) == q.Get(key) {
						t.Fatalf("reused %s", key)
					}
				}
				if previous != nil && previous.Get("ext_agent_host_id") != q.Get("ext_agent_host_id") {
					t.Fatal("host changed across attempts")
				}
				previous = q
			}
		})
	}
}

func TestRegistrationRepairSerializesAcrossManagers(t *testing.T) {
	path := DefaultCredentialPath(t.TempDir())
	if err := writeStoredCredentials(path, storedCredentials{Version: 1, HostID: legacyHost}); err != nil {
		t.Fatal(err)
	}
	broken, err := NewManager(Options{CredentialPath: path, Random: strings.NewReader("")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.registration(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatalf("entropy failure: %v", err)
	}
	if saved, err := readStoredCredentials(path); err != nil || saved.HostID != legacyHost {
		t.Fatal("failed migration changed registration")
	}
	start := make(chan struct{})
	var group sync.WaitGroup
	var ids [6]string
	for i := range ids {
		m, err := NewManager(Options{CredentialPath: path})
		if err != nil {
			t.Fatal(err)
		}
		group.Go(func() {
			<-start
			saved, err := m.registration(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = saved.HostID
		})
	}
	close(start)
	group.Wait()
	saved, err := readStoredCredentials(path)
	if err != nil || !hostURN.MatchString(saved.HostID) {
		t.Fatal("missing repaired host")
	}
	for _, id := range ids {
		if id != saved.HostID {
			t.Fatal("conflicting registrations")
		}
	}
}

func TestRegistrationPreservesExistingRecords(t *testing.T) {
	path := DefaultCredentialPath(t.TempDir())
	m, err := NewManager(Options{CredentialPath: path, Random: strings.NewReader("")})
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureCredentialDirectory(path); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"urn:uuid:846e0a12-af32-45de-9cbc-18641c370202", "urn:ietf:params:oauth:jwk-thumbprint:sha-256:" + legacyHost, "did:key:zExample", "unknown"} {
		if err := writeStoredCredentials(path, storedCredentials{Version: 1, HostID: host}); err != nil {
			t.Fatal(err)
		}
		if s, err := m.registration(t.Context()); err != nil || s.HostID != host {
			t.Fatal("existing host replaced")
		}
	}
	for _, field := range []string{`"client_id":"issued"`, `"account_id":"subject"`, `"access_token":"access"`, `"refresh_token":"refresh"`, `"id_token":"id"`, `"scope":"openid"`, `"access_only":true`, `"pending_identity":true`} {
		raw := `{"version":1,"host_id":"` + legacyHost + `",` + field + `}`
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if s, err := m.registration(t.Context()); err != nil || s.HostID != legacyHost {
			t.Fatalf("unexpected migration for %s", field)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Fatal("record rewritten")
		}
	}
	for _, raw := range []string{`{`, `{}`, `{"version":2,"host_id":"` + legacyHost + `"}`, `{"host_id":"` + legacyHost + `"}`, `{"version":1,"host_id":"` + legacyHost + `","expires_at":1}`, `{"version":1,"host_id":"` + legacyHost + `","unknown":1}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := m.registration(t.Context()); !errors.Is(err, ErrReauthenticationRequired) {
			t.Fatalf("corrupt record: %v", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Fatal("damaged record overwritten")
		}
	}
}
