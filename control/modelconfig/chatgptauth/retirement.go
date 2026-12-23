package chatgptauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/caelis-labs/caelis/platform/filelock"
)

const revokeWarning = "ChatGPT remote revocation unconfirmed; disconnect Caelis in ChatGPT Settings"

// RecoverRetirement resolves a crash between moving the grant out of service
// and committing the last endpoint deletion. No marker means no deletion,
// including a successful sign-in before the first model selection.
func (m *Manager) RecoverRetirement(ctx context.Context) error {
	if _, err := os.Lstat(m.credentialPath + ".retiring"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	lock, err := filelock.Acquire(ctx, m.credentialPath+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	return m.recoverLocked(ctx)
}

func (m *Manager) recoverLocked(ctx context.Context) error {
	path := m.credentialPath
	pending := path + ".retiring"
	s, err := readStoredCredentials(pending)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.connected == nil {
		return errors.New("ChatGPT credential retirement requires Host recovery")
	}
	connected, err := m.connected(ctx)
	if err != nil {
		return err
	}
	// An active file can only be a later replacement or a completed local
	// cleanup. Never restore over it or revoke a replacement grant.
	if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if connected {
			return moveGrant(pending, path)
		}
		if err = writeStoredCredentials(path, s.registration()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err = os.Remove(pending); err != nil {
		return err
	}
	if m.warn != nil {
		m.warn(revokeWarning)
	}
	return syncParent(path)
}

func moveGrant(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncParent(to)
}

func syncParent(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// Retire removes the current grant from the active path before commit.
// The first return is the commit/preparation failure, the second a cleanup
// warning. Remote I/O never holds a credential or manager lock.
func (m *Manager) Retire(ctx context.Context, commit func() error) (error, error) {
	s, err, warning := m.retireLocal(ctx, commit)
	if err == nil && s.RefreshToken != "" {
		remote, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if !m.revoke(remote, s) {
			warning = errors.Join(warning, errors.New(revokeWarning))
		}
	}
	return err, warning
}

func (m *Manager) retireLocal(ctx context.Context, commit func() error) (storedCredentials, error, error) {
	var empty storedCredentials
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	local := context.WithoutCancel(ctx)
	lock, err := filelock.Acquire(local, m.credentialPath+".lock")
	if err != nil {
		return empty, err, nil
	}
	defer lock.Close()
	if err = m.recoverLocked(local); err != nil {
		return empty, err, nil
	}
	path := m.credentialPath
	s, err := readStoredCredentials(path)
	if errors.Is(err, os.ErrNotExist) {
		if commit != nil {
			err = commit()
		} else {
			err = nil
		}
		return empty, err, nil
	}
	if err != nil {
		return empty, err, nil
	}
	if commit == nil {
		return s, nil, m.clearTokensLocked(s)
	}
	pending := path + ".retiring"
	if err = moveGrant(path, pending); err != nil {
		return empty, err, nil
	}
	if err = commit(); err != nil {
		return empty, errors.Join(err, moveGrant(pending, path)), nil
	}
	if err = m.clearTokensLocked(s); err != nil {
		return s, nil, err
	}
	if err = os.Remove(pending); err != nil {
		return s, nil, err
	}
	return s, nil, syncParent(path)
}
