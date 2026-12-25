// Package chatgptauth owns Caelis Control's single-account ChatGPT OAuth
// credentials and authenticated HTTP transport.
package chatgptauth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/internal/retrytransport"
	"github.com/caelis-labs/caelis/platform/filelock"
)

const (
	dynamicClient = "dynamic_agent_client"
	// DefaultIssuer is the trusted OpenAI authorization server.
	DefaultIssuer   = "https://auth.openai.com"
	resource        = "https://api.openai.com/v1"
	callbackAddress = "127.0.0.1:0"
	refreshSkew     = time.Minute
)

// Options configures one single-account OAuth manager. Issuer, HTTPClient,
// BrowserOpener, Headless, Clock, Random, and Listen are primarily injection
// points for focused tests; production callers normally set only
// CredentialPath.
type Options struct {
	// Connected reads canonical endpoint reachability during interrupted retirement.
	Connected func(context.Context) (bool, error)
	// Warn reports interrupted remote revocation without exposing credential data.
	Warn           func(string)
	HTTPClient     *http.Client
	Issuer         string
	CredentialPath string
	BrowserOpener  func(string) error
	Headless       func() bool
	Clock          func() time.Time
	Random         io.Reader
	Listen         func(network string, address string) (net.Listener, error)
}

// LoginOptions controls a browser authorization attempt.
type LoginOptions struct {
	HTTPClient  *http.Client
	OpenBrowser bool

	CallbackTimeout time.Duration
}

// Manager owns the saved refresh and access tokens for the single ChatGPT
// account configured under one Caelis state directory.
type Manager struct {
	connected      func(context.Context) (bool, error)
	warn           func(string)
	issuer         string
	credentialPath string
	httpClient     *http.Client
	browserOpener  func(string) error
	headless       func() bool
	now            func() time.Time
	random         io.Reader
	listen         func(string, string) (net.Listener, error)

	loginMu sync.Mutex
	mu      sync.Mutex

	stored              storedCredentials
	access              accessCredentials
	rejectedAccessToken string
}

type accessCredentials struct {
	token     string
	accountID string
	expiresAt time.Time
}

// DefaultCredentialPath returns the Control-owned ChatGPT credential file below
// the supplied Caelis state directory.
func DefaultCredentialPath(storeDir string) string {
	storeDir = strings.TrimSpace(storeDir)
	if storeDir == "" {
		return ""
	}
	return filepath.Join(storeDir, "providers", "chatgpt", "auth.json")
}

// NewManager constructs a single-account ChatGPT OAuth manager.
func NewManager(opts Options) (*Manager, error) {
	issuer := strings.TrimRight(strings.TrimSpace(opts.Issuer), "/")
	if issuer == "" {
		issuer = DefaultIssuer
	}
	parsedIssuer, err := url.Parse(issuer)
	if err != nil || parsedIssuer.Scheme == "" || parsedIssuer.Host == "" {
		return nil, fmt.Errorf("chatgptauth: issuer must be an absolute URL")
	}
	credentialPath := strings.TrimSpace(opts.CredentialPath)
	if credentialPath == "" {
		return nil, fmt.Errorf("chatgptauth: credential path is required")
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	browserOpener := opts.BrowserOpener
	if browserOpener == nil {
		browserOpener = openBrowser
	}
	headless := opts.Headless
	if headless == nil {
		headless = detectHeadlessEnvironment
	}
	now := opts.Clock
	if now == nil {
		now = time.Now
	}
	random := opts.Random
	if random == nil {
		random = rand.Reader
	}
	listen := opts.Listen
	if listen == nil {
		listen = net.Listen
	}
	return &Manager{
		connected:      opts.Connected,
		warn:           opts.Warn,
		issuer:         issuer,
		credentialPath: credentialPath,
		httpClient:     httpClient,
		browserOpener:  browserOpener,
		headless:       headless,
		now:            now,
		random:         random,
		listen:         listen,
	}, nil
}

// HasCredentials reports whether a structurally valid single-account refresh
// credential is available. It never performs network I/O or refreshes tokens.
func (m *Manager) HasCredentials(ctx context.Context) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadStoredLocked(ctx); err != nil {
		return false
	}
	return m.stored.valid() && !m.stored.PendingIdentity
}

// EnsureAuthenticated renews an existing session or starts an explicit login.
func (m *Manager) EnsureAuthenticated(ctx context.Context, opts LoginOptions) (failure error) {
	state := &exchangeState{}
	ctx = context.WithValue(ctx, exchangeKey{}, state)
	defer func() {
		if failure != nil && !state.started {
			failure = errors.Join(ErrPreparation, failure)
		}
	}()
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := m.accessToken(ctx, opts.HTTPClient)
	if !opts.OpenBrowser || !needsLogin(err) {
		return err
	}
	return m.login(ctx, opts, !m.headless())
}

func needsLogin(err error) bool {
	return !errors.Is(err, ErrStorage) && (errors.Is(err, ErrNoCredentials) || errors.Is(err, ErrReauthenticationRequired))
}

// AuthenticatedClient clones base and installs a request-time OAuth transport.
// The transport is restricted to the ChatGPT backend allowlist, refreshes the
// saved access token with a 60-second expiry skew, and silently refreshes and
// retries one replayable request when the backend rejects that token with 401.
func (m *Manager) AuthenticatedClient(base *http.Client) (*http.Client, error) {
	if m == nil {
		return nil, fmt.Errorf("chatgptauth: manager is nil")
	}
	if base == nil {
		base = &http.Client{}
	}
	clone := *base
	clone.CheckRedirect = noRedirect
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	clone.Transport = &authenticatedTransport{manager: m, base: retrytransport.Wrap(transport)}
	return &clone, nil
}

func (m *Manager) accessToken(ctx context.Context, clientOverride *http.Client) (accessCredentials, error) {
	if m == nil {
		return accessCredentials{}, fmt.Errorf("chatgptauth: manager is nil")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadStoredLocked(ctx); err != nil {
		return accessCredentials{}, err
	}
	if m.access.usableAt(m.now(), refreshSkew) {
		return m.access, nil
	}
	if !m.stored.valid() {
		return accessCredentials{}, ErrNoCredentials
	}
	client := clientOverride
	if client == nil {
		client = m.httpClient
	}
	if err := m.refreshWithFileLockLocked(ctx, client); err != nil {
		return accessCredentials{}, err
	}
	return m.access, nil
}

func (m *Manager) refreshWithFileLockLocked(ctx context.Context, client *http.Client) (err error) {
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return fmt.Errorf("chatgptauth: acquire credential refresh lock: %w", err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("chatgptauth: release credential refresh lock: %w", closeErr))
		}
	}()

	latest, err := m.activeLocked(ctx)
	if needsLogin(err) {
		m.resetCredentialsLocked()
	}
	if err != nil {
		return err
	}
	if !latest.valid() {
		return ErrNoCredentials
	}
	m.stored = latest
	// Terminal refresh and identity failures invalidate the rotating grant.
	defer func() {
		if errors.Is(err, ErrReauthenticationRequired) {
			if clearErr := m.clearTokensLocked(m.stored); clearErr != nil {
				err = clearErr
			}
		}
	}()
	if latest.PendingIdentity {
		if err := m.verifyRotationLocked(ctx, client, latest); err != nil {
			return err
		}
		latest = m.stored
	}
	latestAccess := accessCredentialsFromStored(latest)
	if latestAccess.token != m.rejectedAccessToken && latestAccess.usableAt(m.now(), refreshSkew) {
		m.access = latestAccess
		return nil
	}
	return m.refreshLocked(ctx, client)
}

func (m *Manager) invalidateAccess(token string) {
	if m == nil || strings.TrimSpace(token) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.access.token == token {
		m.access = accessCredentials{}
		m.rejectedAccessToken = token
	}
}

func (a accessCredentials) usableAt(now time.Time, skew time.Duration) bool {
	return strings.TrimSpace(a.token) != "" &&
		strings.TrimSpace(a.accountID) != "" &&
		a.expiresAt.After(now.Add(skew))
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func openBrowser(target string) error {
	var command string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		command, args = "open", []string{target}
	case "windows":
		command, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		command, args = "xdg-open", []string{target}
	}
	cmd := exec.Command(command, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("chatgptauth: open browser: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func detectHeadlessEnvironment() bool {
	if strings.TrimSpace(os.Getenv("SSH_CONNECTION")) != "" || strings.TrimSpace(os.Getenv("SSH_TTY")) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("CI")), "true") || strings.TrimSpace(os.Getenv("CI")) == "1" {
		return true
	}
	switch runtime.GOOS {
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly":
		return strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == ""
	default:
		return false
	}
}

// Models fetches the visible catalog with this manager's authenticated transport.
func (m *Manager) Models(ctx context.Context) ([]modelconfig.SelectableModel, error) {
	return m.ModelsWithCatalog(ctx, nil)
}

// ModelsWithCatalog fetches the visible account catalog and fills omitted
// metadata from catalog when supplied.
func (m *Manager) ModelsWithCatalog(ctx context.Context, catalog *modelcatalog.Store) ([]modelconfig.SelectableModel, error) {
	client, err := m.AuthenticatedClient(m.httpClient)
	if err != nil {
		return nil, err
	}
	return modelconfig.ChatGPTModelsWithCatalog(ctx, client, catalog)
}
