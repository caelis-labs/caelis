package chatgptauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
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

	listener, err := m.listen("tcp", callbackAddress)
	if err != nil {
		return fmt.Errorf("chatgptauth: listen for oauth callback on %s: %w", callbackAddress, errors.Join(ErrListener, err))
	}
	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	authorizationURL := m.authorizationURL(registration, state, nonce, challenge, redirect)
	results := make(chan callbackResult, 1)
	server := callbackServer(state, m.issuer, results)
	serveErrors := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			serveErrors <- err
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	if launchBrowser {
		modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{
			Provider: "chatgpt", Phase: modelconfig.AuthProgressOpeningBrowser, VerificationURL: authorizationURL,
		})
		if err := ctx.Err(); err != nil {
			return err
		}
		// A manual browser link remains available when the desktop opener fails.
		_ = m.browserOpener(authorizationURL)
	}
	modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{
		Provider: "chatgpt", Phase: modelconfig.AuthProgressWaitingForBrowser, VerificationURL: authorizationURL,
	})
	waitCtx := ctx
	if opts.CallbackTimeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, opts.CallbackTimeout)
		defer cancel()
	}
	var result callbackResult
	select {
	case <-waitCtx.Done():
		return fmt.Errorf("chatgptauth: wait for oauth callback: %w", waitCtx.Err())
	case err := <-serveErrors:
		return fmt.Errorf("chatgptauth: serve oauth callback: %w", err)
	case result = <-results:
	}
	if result.err != nil {
		return result.err
	}
	client := opts.HTTPClient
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
		return errors.New("ChatGPT identity changed")
	}
	next := registration.registration()
	next.AccountID = subject
	grantErr := next.install(t, m.now())
	if grantErr != nil && registration.valid() {
		return grantErr
	}
	if err := m.saveRegistration(ctx, registration, next); err != nil {
		return err
	}
	if grantErr != nil {
		return grantErr
	}
	modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{Provider: "chatgpt", Phase: modelconfig.AuthProgressAuthenticated})
	return nil
}

func (m *Manager) saveRegistration(ctx context.Context, registration, next storedCredentials) error {
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := readStoredCredentials(m.credentialPath)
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
	if err := m.recoverLocked(ctx); err != nil {
		return storedCredentials{}, err
	}
	saved, err := readStoredCredentials(m.credentialPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return saved, err
	}
	if err == nil && !saved.legacyPendingHost() {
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

func callbackServer(expectedState, issuer string, results chan<- callbackResult) *http.Server {
	mux := http.NewServeMux()
	var once sync.Once
	mux.HandleFunc("/auth/callback", func(writer http.ResponseWriter, request *http.Request) {
		result := parseCallback(request, expectedState, issuer)
		status := http.StatusOK
		title := "ChatGPT callback received"
		message := "You can close this window and return to Caelis."
		if result.err != nil {
			status = http.StatusBadRequest
			title = "ChatGPT sign-in failed"
			message = result.err.Error()
		}
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		writer.Header().Set("Cache-Control", "no-store")
		writer.WriteHeader(status)
		_, _ = fmt.Fprintf(writer, "<!doctype html><html><body><h1>%s</h1><p>%s</p></body></html>", html.EscapeString(title), html.EscapeString(message))
		if !errors.Is(result.err, errUnexpectedCallback) {
			once.Do(func() { results <- result })
		}
	})
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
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
	if query.Get("error") == "access_denied" {
		return callbackResult{err: ErrAuthorizationDenied}
	}
	if query.Has("error") {
		return callbackResult{err: errors.New("ChatGPT authorization failed")}
	}
	code := strings.TrimSpace(query.Get("code"))
	if code == "" {
		return callbackResult{err: fmt.Errorf("chatgptauth: oauth callback omitted authorization code")}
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
