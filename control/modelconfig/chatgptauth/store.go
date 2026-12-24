package chatgptauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/platform/filelock"
)

const credentialSchemaVersion = 1

type storedCredentials struct {
	AccessOnly bool `json:"access_only,omitempty"`
	// A rotated grant cannot be used until its new ID token is verified.
	PendingIdentity bool `json:"pending_identity,omitempty"`

	HostID       string `json:"host_id"`
	ClientID     string `json:"client_id"`
	Scope        string `json:"scope,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	Version      int    `json:"version"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
	AccessToken  string `json:"access_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

func (s storedCredentials) normalized() storedCredentials {
	if s.Version == 0 {
		s.Version = credentialSchemaVersion
	}
	s.RefreshToken = strings.TrimSpace(s.RefreshToken)
	s.AccountID = strings.TrimSpace(s.AccountID)
	s.AccessToken = strings.TrimSpace(s.AccessToken)
	if s.AccessToken == "" {
		s.ExpiresAt = 0
	}
	return s
}

// Only the unbound v1 record written before #468's first callback is
// replaceable. Remove this migration when support for those files ends.
func (s storedCredentials) legacyPendingHost() bool {
	if s != (storedCredentials{Version: credentialSchemaVersion, HostID: s.HostID}) || len(s.HostID) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s.HostID)
	return err == nil && len(raw) == 32
}

func (s storedCredentials) registration() storedCredentials {
	return storedCredentials{Version: credentialSchemaVersion, HostID: s.HostID, ClientID: s.ClientID, AccountID: s.AccountID}
}

func (s storedCredentials) valid() bool {
	return !s.AccessOnly && strings.TrimSpace(s.RefreshToken) != "" && s.hasIdentityAndScope()
}

// A bound registration can survive a partial token record. Leave pending
// host migrations and disposable bearer snapshots to their own readers.
func (s storedCredentials) incompleteGrant() bool {
	return !s.AccessOnly && s.ClientID != "" && s.AccountID != "" && s != s.registration() && !s.valid()
}

func (s storedCredentials) hasIdentityAndScope() bool {
	s = s.normalized()
	return s.Version == credentialSchemaVersion && s.HostID != "" && s.ClientID != "" && s.ClientID != dynamicClient && s.AccountID != "" && hasPermission(s.Scope)
}

// WriteAccessSnapshot gives a disposable Store only the current bearer token.
// It cannot refresh, revoke, or replace the source grant on expiry or rejection.
func WriteAccessSnapshot(source, destination string) error {
	s, err := readStoredCredentials(source)
	if err != nil {
		return err
	}
	if !s.valid() || !accessCredentialsFromStored(s).usableAt(time.Now(), refreshSkew) {
		return ErrNoCredentials
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return os.ErrExist
	}
	s.AccessOnly = true
	s.RefreshToken, s.IDToken = "", ""
	return writeStoredCredentials(destination, s)
}

func (m *Manager) loadStoredLocked(ctx context.Context) error {
	m.access = accessCredentials{}
	m.stored = storedCredentials{}
	if err := m.RecoverRetirement(ctx); err != nil {
		return errors.Join(ErrStorage, err)
	}
	stored, err := readStoredCredentials(m.credentialPath)
	if errors.Is(err, os.ErrNotExist) {
		m.rejectedAccessToken = ""
		return nil
	}
	if errors.Is(err, errMalformed) || (err == nil && stored.incompleteGrant()) {
		lock, lockErr := filelock.Acquire(ctx, m.credentialPath+".lock")
		if lockErr != nil {
			return errors.Join(ErrStorage, lockErr)
		}
		defer lock.Close()
		stored, err = m.activeLocked(ctx)
		if needsLogin(err) {
			m.rejectedAccessToken = ""
			return err
		}
	}
	if err != nil {
		return errors.Join(ErrStorage, err)
	}

	m.stored = stored
	canUse := stored.valid() || (stored.AccessOnly && stored.RefreshToken == "" && stored.hasIdentityAndScope())
	if access := accessCredentialsFromStored(stored); canUse && access.token != m.rejectedAccessToken && access.usableAt(m.now(), refreshSkew) {
		m.access = access
	}
	return nil
}

// activeLocked reconciles retirement and re-reads the active record under
// the cross-process lock. A prior observation never authorizes deletion.
func (m *Manager) activeLocked(ctx context.Context) (storedCredentials, error) {
	if err := m.recoverLocked(ctx); err != nil {
		return storedCredentials{}, errors.Join(ErrStorage, err)
	}
	s, err := readStoredCredentials(m.credentialPath)
	if errors.Is(err, os.ErrNotExist) {
		return s, ErrNoCredentials
	}
	if err == nil && s.incompleteGrant() {
		if err := writeStoredCredentials(m.credentialPath, s.registration()); err != nil {
			return storedCredentials{}, errors.Join(ErrStorage, err)
		}
		return s.registration(), ErrReauthenticationRequired
	}
	if !errors.Is(err, errMalformed) {
		return s, err
	}
	if err := os.Remove(m.credentialPath); err != nil {
		return s, errors.Join(ErrStorage, err)
	}
	if err := syncParent(m.credentialPath); err != nil {
		return s, errors.Join(ErrStorage, err)
	}
	return s, ErrReauthenticationRequired
}

func accessCredentialsFromStored(stored storedCredentials) accessCredentials {
	if stored.PendingIdentity {
		return accessCredentials{}
	}
	stored = stored.normalized()
	access := accessCredentials{token: stored.AccessToken, accountID: stored.AccountID}
	if stored.ExpiresAt > 0 {
		access.expiresAt = time.Unix(stored.ExpiresAt, 0)
	}
	return access
}

func readStoredCredentials(path string) (storedCredentials, error) {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return storedCredentials{}, err
	}
	if !dir.IsDir() {
		return storedCredentials{}, ErrStorage
	}
	info, err := os.Lstat(path)
	if err != nil {
		return storedCredentials{}, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return storedCredentials{}, fmt.Errorf("chatgptauth: credentials must be owner-only")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return storedCredentials{}, fmt.Errorf("chatgptauth: credential path is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return storedCredentials{}, fmt.Errorf("chatgptauth: read credentials: %w", err)
	}
	// Inspect the schema before decoding fields that a newer version may change.
	var header struct{ Version json.RawMessage }
	if json.Unmarshal(data, &header) == nil && len(header.Version) > 0 {
		var version int
		if json.Unmarshal(header.Version, &version) != nil || version != 0 && version != credentialSchemaVersion {
			return storedCredentials{}, ErrVersion
		}
	}
	var stored storedCredentials
	if err := json.Unmarshal(data, &stored); err != nil {
		return storedCredentials{}, errMalformed
	}
	normalized := stored.normalized()
	// Never let normalization or unrecognized fields disguise a damaged
	// record as an empty registration eligible for automatic replacement.
	if normalized.legacyPendingHost() {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if stored != normalized || decoder.Decode(&stored) != nil {
			return storedCredentials{}, ErrStorage
		}
	}
	stored = normalized
	if strings.TrimSpace(stored.HostID) == "" || stored.Version != credentialSchemaVersion || strings.TrimSpace(stored.ClientID) == dynamicClient {
		return storedCredentials{}, errMalformed
	}
	return stored, nil
}

func writeStoredCredentials(path string, stored storedCredentials) error {
	stored = stored.normalized()
	if strings.TrimSpace(stored.HostID) == "" || stored.Version != credentialSchemaVersion || strings.TrimSpace(stored.ClientID) == dynamicClient {
		return fmt.Errorf("chatgptauth: refusing to persist incomplete credentials")
	}
	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return fmt.Errorf("chatgptauth: encode credentials: %w", err)
	}
	data = append(data, '\n')
	if err := ensureCredentialDirectory(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".auth.json.*.tmp")
	if err != nil {
		return fmt.Errorf("chatgptauth: create credential temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chatgptauth: secure credential temporary file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chatgptauth: write credentials: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chatgptauth: sync credentials: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("chatgptauth: close credentials: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("chatgptauth: commit credentials: %w", err)
	}
	committed = true
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chatgptauth: secure credential file: %w", err)
	}
	// Directory fsync makes the rename durable on Unix. Windows does not
	// support syncing a directory handle through os.File.Sync.
	return syncParent(path)
}

func ensureCredentialDirectory(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("chatgptauth: create credential directory: %w", err)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return errors.New("chatgptauth: expected a private credential directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chatgptauth: secure credential directory: %w", err)
	}
	return nil
}
