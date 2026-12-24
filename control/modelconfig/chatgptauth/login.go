package chatgptauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/platform/filelock"
	"github.com/google/uuid"
)

const oauthScope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

type callbackResult struct {
	code     string
	clientID string
	err      error
}

func (m *Manager) login(ctx context.Context, opts LoginOptions, launchBrowser bool) error {
	state, err := randomURLSafe(m.random, 32)
	if err != nil {
		return fmt.Errorf("chatgptauth: generate oauth state: %w", err)
	}
	verifier, err := randomURLSafe(m.random, 32)
	if err != nil {
		return fmt.Errorf("chatgptauth: generate PKCE verifier: %w", err)
	}
	challengeBytes := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeBytes[:])
	nonce, err := randomURLSafe(m.random, 32)
	if err != nil {
		return err
	}
	registration, err := m.registration(ctx)
	if err != nil {
		return errors.Join(ErrStorage, err)
	}

	// Another manager may have finished sign-in after the initial lookup.
	if registration.valid() {
		_, err := m.accessToken(ctx, opts.HTTPClient)
		return err
	}

	listener, err := m.listen("tcp", callbackAddress)
	if err != nil {
		return fmt.Errorf("chatgptauth: listen for oauth callback on %s: %w", callbackAddress, errors.Join(ErrListener, err))
	}
	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	authorizationURL := m.authorizationURL(registration, state, nonce, challenge, redirect)
	timeout := opts.CallbackTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancelLogin := context.WithTimeout(ctx, timeout)
	defer cancelLogin()

	// A browser opener or headless progress hook can synchronously fetch the
	// callback. Complete the exchange in the handler, never behind that hook.
	var claimed atomic.Bool
	results := make(chan error, 1)
	server := callbackServer(state, m.issuer, func(result callbackResult) error {
		if !claimed.CompareAndSwap(false, true) {
			return errUnexpectedCallback
		}
		err := m.completeLogin(ctx, opts.HTTPClient, registration, result, nonce, verifier, redirect)
		if err == nil {
			err = ctx.Err()
		}
		results <- err
		return err
	})
	serveErrors := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			serveErrors <- err
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if server.Shutdown(shutdownCtx) != nil {
			_ = server.Close()
		}
	}()

	// Join an in-flight exchange before releasing loginMu or classifying
	// its outcome. The login context bounds token, JWKS and lock waits.
	stop := func(err error) error {
		if claimed.CompareAndSwap(false, true) {
			return err
		}
		return <-results
	}

	if launchBrowser {
		modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{
			Provider: "chatgpt", Phase: modelconfig.AuthProgressOpeningBrowser, VerificationURL: authorizationURL,
		})
		if err := ctx.Err(); err != nil {
			return stop(err)
		}
		// A manual browser link remains available when the desktop opener fails.
		_ = m.browserOpener(authorizationURL)
	}
	modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{
		Provider: "chatgpt", Phase: modelconfig.AuthProgressWaitingForBrowser, VerificationURL: authorizationURL,
	})
	select {
	case <-ctx.Done():
		return stop(ctx.Err())
	case err := <-serveErrors:
		return stop(fmt.Errorf("chatgptauth: serve oauth callback: %w", err))
	case err := <-results:
		if err != nil {
			return err
		}
		modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{Provider: "chatgpt", Phase: modelconfig.AuthProgressAuthenticated})
		return nil
	}
}

func (m *Manager) completeLogin(ctx context.Context, client *http.Client, registration storedCredentials, result callbackResult, nonce, verifier, redirect string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if result.err != nil {
		return result.err
	}
	if client == nil {
		client = m.httpClient
	}
	id := registration.ClientID
	if id == "" {
		id = result.clientID
	}
	if id == "" || id == dynamicClient || (result.clientID != "" && id != result.clientID) {
		return errors.New("missing or mismatched ChatGPT client ID")
	}
	// The callback completes registration even if the one-time code expires.
	// Save only the issued client ID until identity and scope are verified.
	if registration.ClientID == "" {
		next := registration
		next.ClientID = id
		if err := m.saveRegistration(ctx, registration, next); err != nil {
			return err
		}
		registration = next
	}
	t, err := m.grant(ctx, client, url.Values{"grant_type": {"authorization_code"}, "client_id": {id}, "code": {result.code}, "code_verifier": {verifier}, "redirect_uri": {redirect}})
	if err != nil {
		return err
	}
	subject, err := m.verifyID(ctx, client, t.IDToken, id, nonce)
	if err != nil {
		return err
	}
	if registration.AccountID != "" && subject != registration.AccountID {
		return ErrReauthenticationRequired
	}
	next := registration.registration()
	next.AccountID = subject
	grantErr := next.install(t, m.now())
	if err := m.saveRegistration(ctx, registration, next); err != nil {
		return err
	}
	return grantErr
}

func (m *Manager) saveRegistration(ctx context.Context, registration, next storedCredentials) error {
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := m.activeLocked(ctx)
	if err != nil {
		return err
	}
	if current != registration {
		return errors.New("ChatGPT registration changed during sign-in")
	}
	return writeStoredCredentials(m.credentialPath, next)
}

func (m *Manager) registration(ctx context.Context) (storedCredentials, error) {
	if err := ensureCredentialDirectory(m.credentialPath); err != nil {
		return storedCredentials{}, err
	}
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return storedCredentials{}, err
	}
	defer lock.Close()
	saved, err := m.activeLocked(ctx)
	if err != nil && !needsLogin(err) {
		return saved, err
	}
	if saved.HostID != "" && !saved.legacyPendingHost() {
		return saved, nil
	}
	host, err := uuid.NewRandomFromReader(m.random)
	if err != nil {
		return saved, err
	}
	saved = storedCredentials{Version: credentialSchemaVersion, HostID: host.URN()}
	return saved, writeStoredCredentials(m.credentialPath, saved)
}

func (m *Manager) authorizationURL(reg storedCredentials, state, nonce, challenge, redirect string) string {
	query := url.Values{
		"response_type": {"code"}, "redirect_uri": {redirect},
		"scope": {oauthScope}, "resource": {resource},
		"nonce": {nonce}, "state": {state},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"ext_agent_host_id": {reg.HostID},
	}
	if reg.ClientID == "" {
		query.Set("client_id", dynamicClient)
		query.Set("agent_name_hint", "Caelis")
	} else {
		query.Set("client_id", reg.ClientID)
	}
	return m.issuer + "/api/accounts/authorize?" + query.Encode()
}

var errUnexpectedCallback = errors.New("chatgptauth: invalid callback or oauth state mismatch")

func parseCallback(request *http.Request, expectedState, issuer string) callbackResult {
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil || (query.Has("iss") && (len(query["iss"]) != 1 || query.Get("iss") != issuer)) {
		return callbackResult{err: errUnexpectedCallback}
	}
	actualState := query.Get("state")
	if request.Method != http.MethodGet || len(query["state"]) != 1 || len(query["client_id"]) > 1 || len(query["code"]) > 1 || len(actualState) != len(expectedState) || subtle.ConstantTimeCompare([]byte(actualState), []byte(expectedState)) != 1 {
		return callbackResult{err: errUnexpectedCallback}
	}
	if (query.Has("client_id") && strings.TrimSpace(query.Get("client_id")) == "") || len(query["error"]) > 1 || (query.Has("error") && query.Has("code")) {
		return callbackResult{err: errUnexpectedCallback}
	}
	if query.Get("error") == "access_denied" {
		return callbackResult{err: ErrAuthorizationDenied}
	}
	if query.Has("error") {
		return callbackResult{err: errors.New("ChatGPT authorization failed")}
	}
	code := strings.TrimSpace(query.Get("code"))
	if code == "" {
		return callbackResult{err: errUnexpectedCallback}
	}
	return callbackResult{code: code, clientID: strings.TrimSpace(query.Get("client_id"))}
}

func randomURLSafe(reader interface{ Read([]byte) (int, error) }, byteCount int) (string, error) {
	buffer := make([]byte, byteCount)
	if _, err := io.ReadFull(reader, buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}
