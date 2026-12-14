package gatewayapp_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/control/appserver"
)

// Hold a peer writer through first admission, model dispatch, receipt replay
// and completion. A lazy startup sweep cannot take its namespace snapshot
// until the writer is released. The addressed Session can still recover.
func TestApplicationPromptDuringIndependentSessionCommitHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	store := filepath.Join(root, "store")
	hold := make(chan struct{})
	provider := &atomicCapabilityProvider{started: make(chan struct{}), hold: hold}
	host := startApplicationHTTPHost(t, store, root, provider)
	defer host.close(t)
	status, err := host.host.SessionStatus(ctx, appserver.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = host.host.ConnectModel(ctx, appserver.ConnectModelRequest{
		WriteBase: appserver.WriteBase{OperationID: "admission-model", ExpectedRevision: &status.Configuration.Revision},
		Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"},
	}); err != nil {
		t.Fatal(err)
	}
	client, _ := connectSessionOwnerHTTP(t, ctx, host, "owner", filepath.Join(root, "app.credential"))
	sid := createApplicationHTTPSession(t, ctx, client, "main")
	slow := createApplicationHTTPSession(t, ctx, client, "other")
	files := sessionfile.NewStore(sessionfile.Config{RootDir: filepath.Join(store, "sessions")})
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := files.UpdateState(ctx, session.UpdateStateRequest{SessionRef: session.SessionRef{SessionID: slow}, Update: func(state map[string]any) (map[string]any, error) {
			close(entered)
			select {
			case <-resume:
				return state, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}})
		done <- err
	}()
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not enter its transaction")
	}
	call, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	input := appserver.PromptRequest{WriteBase: appserver.WriteBase{OperationID: "first-prompt", SessionID: sid}, Input: "BASIC", SourceKind: "user"}
	started := time.Now()
	release := func() {
		if hold != nil {
			close(hold)
			hold = nil
		}
	}
	defer release()
	result, err := client.Prompt(call, input)
	if err != nil || result.Target.TurnID == "" || (result.Outcome != appserver.OutcomeAccepted && result.Outcome != appserver.OutcomeCommitted) {
		t.Fatalf("prompt admission=%s err=%v", result.Outcome, err)
	}
	t.Logf("HTTP prompt accepted in %s with the peer still blocked", time.Since(started))
	select {
	case <-provider.started:
	case <-call.Done():
		t.Fatal(call.Err())
	}
	replay, err := client.Prompt(call, input)
	if err != nil || replay.Target.TurnID != result.Target.TurnID {
		t.Fatalf("lost original Turn on retry: %v", err)
	}
	release()
	waitApplicationHTTPIdle(t, call, client, sid)
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 {
		t.Fatalf("one input caused %d model requests", len(provider.requests))
	}
}
