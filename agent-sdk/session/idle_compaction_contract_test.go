package session_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	sessionmemory "github.com/caelis-labs/caelis/agent-sdk/session/memory"
)

func TestIdleCompactionStateRecoverReceiptsAndInvalidate(t *testing.T) {
	now := time.Date(2026, 10, 28, 1, 0, 0, 0, time.UTC)
	ref := session.SessionRef{AppName: "app", UserID: "user", WorkspaceKey: "ws", SessionID: "s1"}
	state := session.IdleCompactionState{
		Epoch: 2,
		Window: &session.IdleCompactionWindowRecord{
			Source: session.IdleCompactionSource{JobID: "job-1", HostID: "old-host", TurnID: "turn-1"},
			Epoch:  2,
		},
		Attempts: map[string]*session.CompactionAttemptRecord{
			"sealed-old": {
				Invocation: model.Invocation{ID: "sealed-old", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-2 * time.Minute)},
				TurnID:     "turn-1", JobID: "job-1", HostID: "old-host",
				Result: &session.CompactionAttemptResult{
					Outcome:    "completed",
					FinishedAt: now.Add(-time.Minute),
					Usage:      model.Usage{CachedInputTokens: 6000, CacheWriteTokens: 200, CachedInputTokensReported: true, CacheWriteTokensReported: true},
				},
			},
			"unsealed-old": {
				Invocation: model.Invocation{ID: "unsealed-old", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-90 * time.Second)},
				TurnID:     "turn-1", JobID: "job-1", HostID: "old-host",
			},
			"unsealed-current": {
				Invocation: model.Invocation{ID: "unsealed-current", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-10 * time.Second)},
				TurnID:     "turn-2", JobID: "job-2", HostID: "current-host",
			},
		},
	}

	// Ordinary mutation invalidates the historical window without dropping pending receipts.
	state.Invalidate()
	if state.Window != nil || state.Epoch != 3 || len(state.Attempts) != 3 {
		t.Fatalf("after Invalidate: %+v", state)
	}

	events := state.RecoverReceipts("current-host", ref, now)
	if len(events) != 2 {
		t.Fatalf("recovered events = %d, want 2", len(events))
	}
	if _, ok := state.Attempts["unsealed-current"]; !ok || len(state.Attempts) != 1 {
		t.Fatalf("current-host unsealed attempt should remain pending: %+v", state.Attempts)
	}
	for _, event := range events {
		if !session.IsModelInvocationReceipt(event) || session.IsMainInvocationVisibleEvent(event) || session.IsClientReplayEvent(event) {
			t.Fatalf("unexpected recovered receipt visibility: %+v", event)
		}
		sdk := event.Meta["caelis"].(map[string]any)["sdk"].(map[string]any)
		usage := session.UsageSnapshotFromSessionEvent(event)
		switch event.ID {
		case "sealed-old":
			if sdk["outcome"] != "completed" || usage == nil || usage.CacheWriteTokens != 200 {
				t.Fatalf("sealed receipt lost data: %+v", event.Invocation)
			}
		case "unsealed-old":
			if sdk["outcome"] != "unknown" || sdk["usage_status"] != "unknown" || usage != nil {
				t.Fatalf("unsealed receipt fabricated usage: %+v", event.Invocation)
			}
		default:
			t.Fatalf("unexpected receipt ID %q", event.ID)
		}
	}
}

func TestPriorHostCompactionReceiptRecoveryAuthorizationAndFileReplay(t *testing.T) {
	now := time.Date(2026, 10, 28, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("ordinary_stores_do_not_expose_recovery_authority", func(t *testing.T) {
		memStore := sessionmemory.NewStore(sessionmemory.Config{Clock: clock})
		if _, ok := any(memStore).(session.PriorHostCompactionReceiptRecovery); ok {
			t.Fatal("ordinary memory Store exposed recovery authority")
		}
		fileStore := sessionfile.NewStore(sessionfile.Config{RootDir: t.TempDir(), Clock: clock})
		if _, ok := any(fileStore).(session.PriorHostCompactionReceiptRecovery); ok {
			t.Fatal("ordinary file Store exposed recovery authority")
		}
	})

	t.Run("file_prior_host_recovery_settles_legacy_v2_attempts_once", func(t *testing.T) {
		root := t.TempDir()
		authorized := true
		authorize := func(context.Context) (func(), bool) { return func() {}, authorized }
		openStore := func() (*sessionfile.Store, session.PriorHostCompactionReceiptRecovery) {
			store, capability := sessionfile.NewStoreWithPriorHostFences(sessionfile.Config{RootDir: root, Clock: clock}, authorize)
			return sdkctx.UseLogicalFileStore(t, store), capability.(session.PriorHostCompactionReceiptRecovery)
		}

		store, _ := openStore()
		active, err := store.StartSession(t.Context(), session.StartSessionRequest{
			AppName: "compat", UserID: "fixture", Workspace: session.WorkspaceRef{Key: "ws", CWD: t.TempDir()},
		})
		if err != nil {
			t.Fatal(err)
		}
		userMsg := model.NewTextMessage(model.RoleUser, "historical user prompt")
		if _, err := store.AppendEvent(t.Context(), session.AppendEventRequest{
			SessionRef: active.SessionRef,
			Event:      &session.Event{Type: session.EventTypeUser, Message: &userMsg},
		}); err != nil {
			t.Fatal(err)
		}

		// Inject persisted v2 idle_compaction window + pending attempts directly on disk
		// to simulate upgrading a Host with unsettled pre-unification receipts.
		var rolloutPath string
		if err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && filepath.Ext(path) == ".json" && filepath.Base(path) != "index.json" {
				rolloutPath = path
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if rolloutPath == "" {
			t.Fatal("rollout file not found")
		}
		raw, err := os.ReadFile(rolloutPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		doc["idle_compaction"] = session.IdleCompactionState{
			Epoch: 4,
			Window: &session.IdleCompactionWindowRecord{
				Source: session.IdleCompactionSource{JobID: "legacy-job", HostID: "prior-host", TurnID: "turn-old"},
				Epoch:  4,
			},
			Attempts: map[string]*session.CompactionAttemptRecord{
				"legacy-sealed": {
					Invocation: model.Invocation{ID: "legacy-sealed", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-2 * time.Minute)},
					TurnID:     "turn-old", JobID: "legacy-job", HostID: "prior-host",
					Result: &session.CompactionAttemptResult{
						Outcome: "completed", FinishedAt: now.Add(-time.Minute),
						Usage: model.Usage{CachedInputTokens: 6000, CacheWriteTokens: 150, CachedInputTokensReported: true, CacheWriteTokensReported: true},
					},
				},
				"legacy-unsealed": {
					Invocation: model.Invocation{ID: "legacy-unsealed", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-90 * time.Second)},
					TurnID:     "turn-old", JobID: "legacy-job", HostID: "prior-host",
				},
			},
		}
		updated, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rolloutPath, updated, 0o600); err != nil {
			t.Fatal(err)
		}

		store, recovery := openStore()
		authorized = false
		if err := recovery.RecoverCompactionReceipts(t.Context(), active.SessionRef, "next-host"); err == nil {
			t.Fatal("unauthorized Host recovered legacy compaction receipts")
		}
		authorized = true
		if err := recovery.RecoverCompactionReceipts(t.Context(), active.SessionRef, "next-host"); err != nil {
			t.Fatal(err)
		}
		// Repeated recovery must be idempotent.
		if err := recovery.RecoverCompactionReceipts(t.Context(), active.SessionRef, "next-host"); err != nil {
			t.Fatal(err)
		}

		loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef, IncludeTransient: true})
		if err != nil {
			t.Fatal(err)
		}
		receipts := map[string]*session.Event{}
		for _, event := range loaded.Events {
			if session.IsModelInvocationReceipt(event) {
				receipts[event.ID] = event
			}
		}
		if len(receipts) != 2 || receipts["legacy-sealed"] == nil || receipts["legacy-unsealed"] == nil {
			t.Fatalf("recovered receipts = %+v, want legacy-sealed and legacy-unsealed", receipts)
		}
	})
}
