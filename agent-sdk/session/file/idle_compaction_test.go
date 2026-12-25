package file

import (
	"context"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
)

func TestLegacyIdleWindowInvalidatedOnTaskWriteWhileKeepingPendingReceipts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 28, 1, 0, 0, 0, time.UTC)
	root := t.TempDir()
	store, capability := NewStoreWithPriorHostFences(Config{RootDir: root, Clock: func() time.Time { return now }}, func(context.Context) (func(), bool) {
		return func() {}, true
	})
	store = sdkctx.UseLogicalFileStore(t, store)

	active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "compat", UserID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	msg := model.NewTextMessage(model.RoleAssistant, "complete source")
	if _, err := store.AppendEvent(t.Context(), session.AppendEventRequest{
		SessionRef: active.SessionRef,
		Event:      &session.Event{Type: session.EventTypeAssistant, Message: &msg},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate persisted pre-unification idle_compaction state containing both
	// an active window and an unsettled prior-Host attempt receipt.
	doc, err := store.readDocumentForRef(active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	doc.Idle = session.IdleCompactionState{
		Epoch: 1,
		Window: &session.IdleCompactionWindowRecord{
			Source: session.IdleCompactionSource{JobID: "legacy-job", HostID: "prior-host", TurnID: "turn-1"},
			Epoch:  1,
		},
		Attempts: map[string]*session.CompactionAttemptRecord{
			"pending-receipt": {
				Invocation: model.Invocation{ID: "pending-receipt", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-time.Minute)},
				TurnID:     "turn-1", JobID: "legacy-job", HostID: "prior-host",
			},
		},
	}
	if err := store.writeFenceDocument(t.Context(), doc); err != nil {
		t.Fatal(err)
	}

	entry := &task.Entry{TaskID: "running", Kind: task.KindCommand, Session: active.SessionRef, State: task.StateRunning, Running: true}
	if err := NewTaskStore(store).Upsert(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	reopened, reopenedCap := NewStoreWithPriorHostFences(Config{RootDir: root, Clock: func() time.Time { return now }}, func(context.Context) (func(), bool) {
		return func() {}, true
	})
	reopened = sdkctx.UseLogicalFileStore(t, reopened)
	afterTask, err := reopened.readDocumentForRef(active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if afterTask.Idle.Window != nil {
		t.Fatal("historical idle window survived task write and reopen")
	}
	if len(afterTask.Idle.Attempts) != 1 {
		t.Fatalf("pending receipt dropped on task write: %+v", afterTask.Idle.Attempts)
	}
	_ = capability
	recovery := reopenedCap.(session.PriorHostCompactionReceiptRecovery)
	if err := recovery.RecoverCompactionReceipts(t.Context(), active.SessionRef, "new-host"); err != nil {
		t.Fatal(err)
	}
	loaded, err := reopened.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef, IncludeTransient: true})
	if err != nil {
		t.Fatal(err)
	}
	foundReceipt := false
	for _, ev := range loaded.Events {
		if session.IsModelInvocationReceipt(ev) && ev.ID == "pending-receipt" {
			foundReceipt = true
		}
	}
	if !foundReceipt {
		t.Fatal("pending receipt was not recovered into durable journal")
	}
}
