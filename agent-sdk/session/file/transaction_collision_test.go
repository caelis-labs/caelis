package file

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// CLI -session accepts both IDs verbatim. Fix the clock so only the
// workspace directory distinguishes their physical rollout paths.
func reportSessions(t *testing.T) (*Store, session.StartSessionRequest, session.StartSessionRequest) {
	t.Helper()
	at := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	store := NewStore(Config{RootDir: t.TempDir(), Clock: func() time.Time { return at }})
	request := func(id, workspace string) session.StartSessionRequest {
		return session.StartSessionRequest{
			AppName: "caelis", UserID: "user", PreferredSessionID: id,
			Workspace: session.WorkspaceRef{Key: workspace}, Title: id,
		}
	}
	return store, request("日报", "north"), request("周报", "south")
}

func startReport(t *testing.T, store *Store, req session.StartSessionRequest) session.Session {
	t.Helper()
	active, err := store.StartSession(t.Context(), req)
	if err != nil || active.SessionID != req.PreferredSessionID || active.WorkspaceKey != req.Workspace.Key {
		t.Fatalf("start %s: %#v, %v", req.PreferredSessionID, active, err)
	}
	return active
}

func TestSessionRecoveryCollidingNames(t *testing.T) {
	for _, operation := range []string{"receipt", "create"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store, daily, weekly := reportSessions(t)
			a := startReport(t, store, daily)
			var b session.Session
			if operation == "receipt" {
				b = startReport(t, store, weekly)
			}
			interruptAppend(t, store, a)
			doc := store.newDocumentPath(a)
			before, err := os.ReadFile(transactionPath(doc))
			if err != nil {
				t.Fatal(err)
			}
			peer := NewStore(Config{RootDir: store.rootDir, Clock: store.now})
			fault := errors.New("daily report sync failed")
			peer.durability.syncFile = func(f *os.File) error {
				if strings.HasPrefix(f.Name(), doc+".") {
					return fault
				}
				return f.Sync()
			}
			if operation == "create" {
				if _, err := peer.Session(ctx, session.SessionRef{SessionID: weekly.PreferredSessionID}); !errors.Is(err, session.ErrSessionNotFound) {
					t.Errorf("inspect before create: %v", err)
				}
				b = startReport(t, peer, weekly)
			}
			interruptAppend(t, store, b)
			receipt, err := peer.EventReceipt(ctx, b.SessionRef, "event-"+b.SessionID)
			if err != nil || receipt == nil || receipt.Seq != 1 || receipt.SessionID != b.SessionID {
				t.Fatalf("weekly receipt: %#v, %v", receipt, err)
			}
			if after, err := os.ReadFile(transactionPath(doc)); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("daily report WAL changed: %v", err)
			}
			if _, err := peer.Session(ctx, a.SessionRef); !errors.Is(err, fault) {
				t.Fatalf("daily report lost its own failure: %v", err)
			}
			reopened := NewStore(Config{RootDir: store.rootDir})
			checkIsolatedEvent(t, reopened, a)
			checkIsolatedEvent(t, reopened, b)
		})
	}
}

func TestSessionRecoveryCollidingUnindexedCreation(t *testing.T) {
	t.Parallel()
	store, daily, weekly := reportSessions(t)
	ctx := t.Context()
	store.transactionFault = func(phase string) error {
		if phase == "after_commit" {
			return errors.New("interrupted creation")
		}
		return nil
	}
	a, err := store.StartSession(ctx, daily)
	if !session.IsCommitted(err) || a.SessionID != daily.PreferredSessionID {
		t.Fatalf("daily creation: %#v, %v", a, err)
	}
	store.transactionFault = nil
	path := transactionPath(store.newDocumentPath(a))
	samePath := weekly
	samePath.Workspace = daily.Workspace
	if _, err := store.StartSession(ctx, samePath); !errors.Is(err, session.ErrInvalidSession) {
		t.Fatalf("reused occupied rollout: %v", err)
	}
	startReport(t, store, weekly)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("weekly creation consumed the unindexed daily WAL: %v", err)
	}
	peer := NewStore(Config{RootDir: store.rootDir, Clock: func() time.Time { return a.CreatedAt.Add(24 * time.Hour) }})
	daily.Title = "replacement"
	if got := startReport(t, peer, daily); !got.CreatedAt.Equal(a.CreatedAt) || got.Title != a.Title {
		t.Fatalf("replaced original creation: %#v", got)
	}
}
