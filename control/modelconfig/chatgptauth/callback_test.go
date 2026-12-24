package chatgptauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCallbackOutcomeAndIsolation(t *testing.T) {
	for _, scenario := range []string{"denied", "timeout", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if scenario == "timeout" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return nil, errors.New("secret-fixture")
			})}
			open := func(target string) error {
				u, err := url.Parse(target)
				if err != nil {
					t.Fatal(err)
				}
				q := u.Query()
				send := func(params string, status int, title string) {
					resp, err := http.Get(q.Get("redirect_uri") + "?" + params)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					page := string(body)
					if err != nil || resp.StatusCode != status || !strings.Contains(page, title) || strings.Contains(page, "Signed in to ChatGPT") || strings.Contains(page, "secret-fixture") || strings.Contains(page, q.Get("state")) {
						t.Fatalf("unexpected callback: %d %v", resp.StatusCode, err)
					}
					h := resp.Header
					if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || strings.Count(page, "data:image/svg+xml;base64,") != 2 {
						t.Fatal("missing callback protections or mark")
					}
				}
				send("state=wrong&code=secret-fixture", 400, "Sign-in failed")
				prefix := "state=" + q.Get("state")
				send(prefix, 400, "Sign-in failed")
				grant := prefix + "&code=secret-fixture&client_id=issued"
				switch scenario {
				case "denied":
					send(prefix+"&error=access_denied&error_description=secret-fixture", 400, "Sign-in canceled")
				case "timeout":
					send(grant, 408, "Sign-in timed out")
				default:
					send(grant, 400, "Sign-in failed")
					send(grant, 400, "Sign-in failed")
				}
				return nil
			}
			m, _ := NewManager(Options{CredentialPath: DefaultCredentialPath(t.TempDir()), Headless: func() bool { return false }, BrowserOpener: open, HTTPClient: client})
			err := m.EnsureAuthenticated(t.Context(), LoginOptions{OpenBrowser: true, CallbackTimeout: time.Second})
			if scenario == "denied" {
				if calls != 0 || !errors.Is(err, ErrAuthorizationDenied) || !errors.Is(err, ErrPreparation) {
					t.Fatal(err)
				}
			} else if calls != 1 || err == nil || errors.Is(err, ErrPreparation) || (scenario == "timeout" && !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}
