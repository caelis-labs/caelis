package chatgptauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/platform/filelock"
)

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
}

func hasPermission(scope string) bool {
	return slices.Contains(strings.Fields(scope), "chatgpt.tokens.use.direct")
}

func (s *storedCredentials) install(t tokenResponse, now time.Time) error {
	if t.AccessToken == "" || t.ExpiresIn <= 0 || !hasPermission(t.Scope) || t.RefreshToken == "" || (t.TokenType != "" && !strings.EqualFold(t.TokenType, "Bearer")) {
		return ErrReauthenticationRequired
	}
	s.AccessToken = t.AccessToken
	s.RefreshToken = t.RefreshToken
	s.IDToken = t.IDToken
	s.ExpiresAt = now.Unix() + t.ExpiresIn
	s.Scope = t.Scope
	return nil
}

func request(ctx context.Context, client *http.Client, target string, form url.Values) (*http.Response, error) {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	c := *client
	c.CheckRedirect = noRedirect
	return c.Do(req)
}

func (m *Manager) grant(ctx context.Context, client *http.Client, form url.Values) (tokenResponse, error) {
	form.Set("resource", resource)
	resp, err := request(ctx, client, m.issuer+"/api/accounts/oauth/token", form)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()
	var t tokenResponse
	if resp.StatusCode != 200 {
		var problem struct{ Error json.RawMessage }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&problem)
		var code string
		if json.Unmarshal(problem.Error, &code) != nil {
			var detail struct{ Code string }
			_ = json.Unmarshal(problem.Error, &detail)
			code = detail.Code
		}
		switch code {
		case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
			return t, ErrReauthenticationRequired
		}
		return t, errors.New("ChatGPT token request failed: " + resp.Status)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t)
	return t, err
}

func (m *Manager) refreshLocked(ctx context.Context, client *http.Client) (result error) {
	// A terminal refresh failure invalidates the entire rotating token set.
	// Transient failures leave the last durable grant untouched.
	defer func() {
		if errors.Is(result, ErrReauthenticationRequired) {
			if err := m.clearTokensLocked(m.stored); err != nil {
				result = err
			}
		}
	}()

	s := m.stored
	t, err := m.grant(ctx, client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.RefreshToken}, "client_id": {s.ClientID}})
	if err != nil {
		return err
	}
	if t.Scope == "" {
		t.Scope = s.Scope
	}
	if t.RefreshToken == "" {
		t.RefreshToken = s.RefreshToken
	}
	if t.IDToken == "" {
		t.IDToken = s.IDToken
	} else {
		sub, err := m.verifyID(ctx, client, t.IDToken, s.ClientID, "")
		if err != nil {
			return err
		}
		if sub != s.AccountID {
			return ErrReauthenticationRequired
		}
	}
	if err = s.install(t, m.now()); err != nil {
		return err
	}
	if err = writeStoredCredentials(m.credentialPath, s); err != nil {
		return err
	}
	m.stored = s
	m.access = accessCredentialsFromStored(s)
	m.rejectedAccessToken = ""
	return nil
}

// SignOut ends the renewable session and retains only the host and registration.
func (m *Manager) SignOut(ctx context.Context) error {
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	s, err := readStoredCredentials(m.credentialPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var warning error
	if s.RefreshToken != "" && !m.revoke(ctx, s) {
		warning = errors.New("ChatGPT remote revocation unconfirmed; disconnect Caelis in ChatGPT Settings")
	}
	return errors.Join(warning, m.clearTokensLocked(s))
}

func (m *Manager) clearTokensLocked(s storedCredentials) error {
	m.access = accessCredentials{}
	m.stored = storedCredentials{}
	m.rejectedAccessToken = ""
	return writeStoredCredentials(m.credentialPath, s.registration())
}

func (m *Manager) revoke(ctx context.Context, s storedCredentials) bool {
	var discovery struct {
		Endpoint string `json:"revocation_endpoint"`
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Second << (attempt - 1)):
			}
		}
		if discovery.Endpoint == "" {
			if err := fetchJSON(ctx, m.httpClient, m.issuer+"/.well-known/openid-configuration", &discovery); err != nil {
				discovery.Endpoint = ""
				continue
			}
			if !strings.HasPrefix(discovery.Endpoint, m.issuer+"/") {
				return false
			}
		}
		resp, err := request(ctx, m.httpClient, discovery.Endpoint, url.Values{"token": {s.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {s.ClientID}})
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return resp.StatusCode == 200
			}
		}
	}
	return false
}
