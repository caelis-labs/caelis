package file

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestSessionRecoveryPropagatesWALStatError(t *testing.T) {
	store := NewStore(Config{RootDir: t.TempDir()})
	// NUL forces a metadata failure distinct from a missing WAL on every OS.
	path := filepath.Join(store.rootDir, "invalid\x00name")
	for _, held := range []bool{true, false} {
		recovery := transactionRecovery{pointHeld: held}
		err := store.recoverPendingTransaction(t.Context(), path, "owner", &recovery)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != path || os.IsNotExist(err) {
			t.Fatalf("pointHeld=%v: metadata failure lost: %v", held, err)
		}
	}
}

func TestIndependentSessionDuringSlowCommit(t *testing.T) {
	for _, block := range []string{"marker", "transaction", "creation", "recovery"} {
		t.Run(block, func(t *testing.T) { exerciseSlowCommit(t, block) })
	}
}

func exerciseSlowCommit(t *testing.T, block string) {
	store := NewStore(Config{RootDir: t.TempDir()})
	start := func(id string) session.Session {
		active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	b := start("other")
	var a session.Session
	a.SessionID = "slow"
	if block != "creation" {
		a = start("slow")
	}
	if block == "recovery" {
		interruptAppend(t, store, b)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	store.durability.syncFile = func(f *os.File) error {
		match := strings.HasPrefix(f.Name(), store.newDocumentPath(a)+".")
		if block == "creation" {
			match = strings.Contains(f.Name(), "-slow.json.")
		}
		if block == "marker" {
			match = f.Name() == store.transactionRecoveryMarkerPath()
		}
		if match && blocked.CompareAndSwap(false, true) {
			close(entered)
			<-resume
		}
		return f.Sync()
	}
	done := make(chan error, 1)
	go func() {
		if block == "creation" {
			_, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: a.SessionID})
			done <- err
			return
		}
		_, err := store.AppendEvent(t.Context(), isolationAppend(a))
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("did not block: %v", err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("no sync")
	}
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	peer := NewStore(Config{RootDir: store.rootDir})
	if block == "recovery" {
		// The other writer has published its marker but no WAL yet. A
		// sweep here could later clear its token after a failed commit.
		peer.transactionRecoveryScan = func() { t.Error("certified a sweep while a different writer could still publish its WAL") }
	}
	// An exclusive listing waiting behind the stalled file must not form a
	// convoy across unrelated reads, writes, or first-time Worker creation.
	listing, stopListing := context.WithCancel(t.Context())
	listed := make(chan error, 1)
	go func() { _, err := peer.ListSessions(listing, session.ListSessionsRequest{}); listed <- err }()
	defer func() {
		stopListing()
		if err := <-listed; !errors.Is(err, context.Canceled) {
			t.Errorf("listing crossed active commit: %v", err)
		}
	}()
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := peer.Session(short, a.SessionRef); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same session escaped barrier: %v", err)
	}
	if block == "transaction" {
		childCtx, stop := context.WithTimeout(t.Context(), 15*time.Second)
		defer stop()
		cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestSessionPointLockPeer$", "--", store.rootDir)
		cmd.Env = append(os.Environ(), "CAELIS_TEST_POINT_LOCK_PEER=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("peer: %v %s", err, out)
		}
	}
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	if block == "recovery" {
		if got, err := peer.LoadSession(ctx, session.LoadSessionRequest{SessionRef: b.SessionRef}); err != nil || len(got.Events) != 1 || got.Session.Revision != 1 {
			t.Fatalf("independent recovery stalled: %v, %d events", err, len(got.Events))
		}
	} else if _, err := store.AppendEvent(ctx, isolationAppend(b)); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.StartSession(ctx, session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: "new-worker"}); err != nil {
		t.Fatalf("new Worker blocked by unrelated append: %v", err)
	}
	got, err := peer.Events(ctx, session.EventsRequest{SessionRef: b.SessionRef})
	if err != nil || len(got) != 1 {
		t.Fatalf("independent session: %v, %d events", err, len(got))
	}
}

func TestSessionPointLockPeer(t *testing.T) {
	if os.Getenv("CAELIS_TEST_POINT_LOCK_PEER") != "1" {
		return
	}
	peer := NewStore(Config{RootDir: os.Args[len(os.Args)-1]})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := peer.Session(ctx, session.SessionRef{SessionID: "slow"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same Session escaped process lock: %v", err)
	}
	if _, err := peer.Session(t.Context(), session.SessionRef{SessionID: "other"}); err != nil {
		t.Fatalf("peer read blocked: %v", err)
	}
	create, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if _, err := peer.StartSession(create, session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: "first-peer-worker"}); err != nil {
		t.Fatalf("fresh peer creation blocked: %v", err)
	}
}

func TestOverlappingFailurePreservesPendingWAL(t *testing.T) {
	store := NewStore(Config{RootDir: t.TempDir()})
	a, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "app", UserID: "user", PreferredSessionID: "b"})
	if err != nil {
		t.Fatal(err)
	}
	peer := NewStore(Config{RootDir: store.rootDir})
	store.transactionFault = func(phase string) error {
		if phase == "after_commit" {
			interruptAppend(t, peer, b)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := store.AppendEvent(ctx, isolationAppend(a)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.transactionRecoveryMarkerPath()); err != nil {
		t.Fatal("lost overlapping WAL marker", err)
	}
	if _, err := peer.ListSessions(ctx, session.ListSessionsRequest{}); err != nil {
		t.Fatal(err)
	}
	checkIsolatedEvent(t, peer, a)
	checkIsolatedEvent(t, peer, b)
	if _, err := os.Stat(store.transactionRecoveryMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("stale marker: %v", err)
	}
}

func TestOverlappingSuccessCleansMarkerInCompletionOrder(t *testing.T) {
	files := NewStore(Config{RootDir: t.TempDir()})
	peer := NewStore(Config{RootDir: files.rootDir})
	if err := files.updateTransactionMarker(t.Context(), "a\n", true); err != nil {
		t.Fatal(err)
	}
	if err := peer.updateTransactionMarker(t.Context(), "b\n", true); err != nil {
		t.Fatal(err)
	}
	if err := files.updateTransactionMarker(t.Context(), "a\n", false); err != nil {
		t.Fatal(err)
	}
	if marker, err := peer.readTransactionRecoveryMarker(); err != nil || marker.generation != "b\n" {
		t.Fatalf("lost active generation: %v %v", marker, err)
	}
	if err := peer.updateTransactionMarker(t.Context(), "b\n", false); err != nil {
		t.Fatal(err)
	}
	if marker, err := peer.readTransactionRecoveryMarker(); err != nil || marker.present {
		t.Fatalf("clean overlap left a dirty namespace: %v %v", marker, err)
	}
}

func TestInterruptedMarkerCannotDisownOtherSession(t *testing.T) {
	files := NewStore(Config{RootDir: t.TempDir()})
	for _, token := range []string{"b\n", "a\n"} {
		if err := files.updateTransactionMarker(t.Context(), token, true); err != nil {
			t.Fatal(err)
		}
	}
	path := files.transactionRecoveryMarkerPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Stop a replacement after writing one complete line. A finishing
	// writer must not be able to erase the signal for the missing suffix.
	if err := os.Truncate(path, int64(len(data)-len("b\n"))); err != nil {
		t.Fatal(err)
	}
	if err := files.updateTransactionMarker(t.Context(), "a\n", false); err != nil {
		t.Fatal(err)
	}
	if marker, err := files.readTransactionRecoveryMarker(); err != nil || !marker.present {
		t.Fatalf("lost recovery signal: %v %v", marker, err)
	}
}
