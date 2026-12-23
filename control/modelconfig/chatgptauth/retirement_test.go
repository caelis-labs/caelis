package chatgptauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLogoutReleasesBeforeRemote(t *testing.T) {
	path, _ := testChatGPTGrant(t)
	started, release := make(chan struct{}), make(chan struct{})
	m, _ := NewManager(Options{CredentialPath: path, HTTPClient: &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}})
	done := make(chan error, 1)
	go func() { done <- m.SignOut(t.Context()) }()
	<-started
	defer func() {
		close(release)
		if err := <-done; err == nil {
			t.Error("missing warning")
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { _, err := m.accessToken(ctx, nil); result <- err }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, ErrNoCredentials) && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("credential lookup blocked by revocation")
	}
}

func TestRetirementRecovery(t *testing.T) {
	for _, connected := range []bool{true, false} {
		path, s := testChatGPTGrant(t)
		m, _ := NewManager(Options{CredentialPath: path, Connected: func(context.Context) (bool, error) { return connected, nil }})
		if err := moveGrant(path, path+".retiring"); err != nil {
			t.Fatal(err)
		}
		if m.HasCredentials(t.Context()) != connected {
			t.Fatalf("connected=%v", connected)
		}
		got, err := readStoredCredentials(path)
		if !connected {
			s = s.registration()
		}
		if err != nil || got != s {
			t.Fatal("wrong recovery")
		}
	}
}
func TestRetirementRollbackAndReplacement(t *testing.T) {
	path, s := testChatGPTGrant(t)
	m, _ := NewManager(Options{CredentialPath: path, Connected: func(context.Context) (bool, error) { return false, nil }})
	if !m.HasCredentials(t.Context()) {
		t.Fatal("lost prepared grant")
	}
	conflict := errors.New("CAS conflict")
	err, _ := m.Retire(t.Context(), func() error {
		if _, err := readStoredCredentials(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("active grant during commit")
		}
		return conflict
	})
	if !errors.Is(err, conflict) || !m.HasCredentials(t.Context()) {
		t.Fatal("rollback failed")
	}
	if err := moveGrant(path, path+".retiring"); err != nil {
		t.Fatal(err)
	}
	s.RefreshToken = "replacement"
	if err := writeStoredCredentials(path, s); err != nil {
		t.Fatal(err)
	}
	if err := m.RecoverRetirement(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := readStoredCredentials(path); err != nil || got != s {
		t.Fatal("overwrote replacement")
	}
}

func TestRetirementWriteFailureBlocksCachedGrant(t *testing.T) {
	path, _ := testChatGPTGrant(t)
	opts := Options{CredentialPath: path, Connected: func(context.Context) (bool, error) { return false, nil }, HTTPClient: &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	m, _ := NewManager(opts)
	other, _ := NewManager(opts)
	if !other.HasCredentials(t.Context()) {
		t.Fatal("fixture not loaded")
	}
	failure, warning := m.Retire(t.Context(), func() error {
		// Force the atomic registration replacement to fail after CAS.
		return os.Mkdir(path, 0700)
	})
	if failure != nil || warning == nil {
		t.Fatalf("expected cleanup warning: %v %v", failure, warning)
	}
	if _, err := os.Stat(path + ".retiring"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := other.accessToken(t.Context(), nil); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("reused old grant: %v", err)
	}
	if other.stored.RefreshToken != "" || other.access.token != "" {
		t.Fatal("retained token")
	}
}

func TestRetirementSerializesRefreshAcrossManagers(t *testing.T) {
	path, _ := testChatGPTGrant(t)
	ready, release := make(chan struct{}), make(chan struct{})
	opts := Options{CredentialPath: path, Connected: func(context.Context) (bool, error) { return false, nil }, HTTPClient: &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	m, _ := NewManager(opts)
	other, _ := NewManager(opts)
	done := make(chan error, 1)
	go func() {
		err, _ := m.Retire(t.Context(), func() error { close(ready); <-release; return nil })
		done <- err
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("failed before commit: %v", err)
	}
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { _, err := other.accessToken(ctx, nil); result <- err }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("credential lock blocked cancellation")
	}
}
