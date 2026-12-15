package file

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func interruptedSessionAppend(t *testing.T) (*Store, session.Session, session.Session) {
	t.Helper()
	store := NewStore(Config{RootDir: t.TempDir()})
	start := func(id string) session.Session {
		t.Helper()
		active, err := store.StartSession(t.Context(), session.StartSessionRequest{
			AppName: "caelis", UserID: "user", PreferredSessionID: id,
		})
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	a, b := start("a"), start("b")
	interruptAppend(t, store, a)
	return store, a, b
}

func interruptAppend(t *testing.T, store *Store, active session.Session) {
	t.Helper()
	crash := errors.New("interrupted after WAL rename")
	store.transactionFault = func(phase string) error {
		if phase == "after_commit" {
			return crash
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := store.AppendEvent(ctx, isolationAppend(active))
	store.transactionFault = nil
	if !session.IsCommitted(err) || !errors.Is(err, crash) {
		t.Fatalf("append %s = %v, want committed maintenance failure", active.SessionID, err)
	}
}

func isolationAppend(active session.Session) session.AppendEventRequest {
	msg := model.NewTextMessage(model.RoleUser, "message-"+active.SessionID)
	return session.AppendEventRequest{SessionRef: active.SessionRef, Event: &session.Event{
		ID: "event-" + active.SessionID, Type: session.EventTypeUser, Message: &msg,
	}}
}

// A successful point recovery has already updated its index row. Do not
// acquire another SQLite writer while holding the exclusive namespace
// gate just to remove a clean marker.
func TestIndexedRecoveryDoesNotRewriteEmptyRetainedIndex(t *testing.T) {
	store, a, b := interruptedSessionAppend(t)
	db, err := store.openSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	held := false
	store.transactionRecoveryScan = func() {
		if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		held = true
	}
	loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: a.SessionRef})
	store.transactionRecoveryScan = nil
	if !held {
		t.Fatal("did not reach marker cleanup after recovering the WAL", err)
	}
	if _, releaseErr := db.Exec("ROLLBACK"); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if err != nil || len(loaded.Events) != 1 || loaded.Events[0].ID != "event-a" {
		t.Fatalf("point recovery depended on an unrelated SQLite writer: %v", err)
	}
	if _, err := os.Stat(store.transactionRecoveryMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("clean recovery marker not retired: %v", err)
	}
	if _, err := store.AppendEvent(t.Context(), isolationAppend(b)); err != nil {
		t.Fatal(err)
	}
	checkIsolatedEvent(t, store, a)
	checkIsolatedEvent(t, store, b)
}

func TestCleanRecoverySweepDoesNotNeedSQLiteWriter(t *testing.T) {
	store := NewStore(Config{RootDir: t.TempDir()})
	if _, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "caelis", UserID: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := store.updateTransactionMarker(t.Context(), "interrupted\n", true); err != nil {
		t.Fatal(err)
	}
	db, err := store.openSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = db.Exec("ROLLBACK") }()
	list, err := store.ListSessions(t.Context(), session.ListSessionsRequest{})
	if err != nil || len(list.Sessions) != 1 {
		t.Fatal("clean sweep tried to acquire another writer", err)
	}
	if _, err := os.Stat(store.transactionRecoveryMarkerPath()); !os.IsNotExist(err) {
		t.Fatal("stale marker", err)
	}
}

func TestSessionRecoveryDoesNotChargeOtherSessionForPendingWAL(t *testing.T) {
	t.Parallel()
	store, a, b := interruptedSessionAppend(t)
	doc := store.newDocumentPath(a)
	before, err := os.ReadFile(transactionPath(doc))
	if err != nil {
		t.Fatal(err)
	}
	peer := NewStore(Config{RootDir: store.rootDir})
	peer.transactionRecoveryScan = func() { t.Error("indexed point access scanned the root") }
	peer.durability.syncFile = func(f *os.File) error {
		if strings.HasPrefix(f.Name(), doc+".") {
			return context.DeadlineExceeded
		}
		return f.Sync()
	}
	ctx := t.Context()
	if _, err := peer.Events(ctx, session.EventsRequest{SessionRef: b.SessionRef}); err != nil {
		t.Fatalf("read B while A pending: %v", err)
	}
	if _, err := peer.AppendEvent(ctx, isolationAppend(b)); err != nil {
		t.Fatalf("write B while A pending: %v", err)
	}
	if _, err := peer.LoadSession(ctx, session.LoadSessionRequest{SessionRef: a.SessionRef}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("load A lost its own recovery failure: %v", err)
	}
	peer.transactionRecoveryScan = nil
	if _, err := peer.ListSessions(ctx, session.ListSessionsRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("listing lost recovery failure: %v", err)
	}
	if after, err := os.ReadFile(transactionPath(doc)); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("A WAL lost or changed: %v", err)
	}
	for _, active := range []session.Session{a, b} {
		checkIsolatedEvent(t, store, active)
	}
}

func checkIsolatedEvent(t *testing.T, store *Store, active session.Session) {
	t.Helper()
	got, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
	if err != nil || got.Session.Revision != 1 || len(got.Events) != 1 || got.Events[0].ID != "event-"+active.SessionID || got.Events[0].Seq != 1 {
		t.Fatalf("%s after recovery = %#v, %v", active.SessionID, got, err)
	}
	receipt, err := store.EventReceipt(t.Context(), active.SessionRef, got.Events[0].ID)
	if err != nil || receipt == nil || receipt.SessionID != active.SessionID || !reflect.DeepEqual(receipt, got.Events[0]) {
		t.Fatalf("%s receipt = %#v, %v", active.SessionID, receipt, err)
	}
}

func TestSessionRecoveryAllowsProgressDuringDocumentSync(t *testing.T) {
	t.Parallel()
	store, a, b := interruptedSessionAppend(t)
	doc := store.newDocumentPath(a)
	entered, release := make(chan struct{}), make(chan struct{})
	store.durability.syncFile = func(f *os.File) error {
		if strings.HasPrefix(f.Name(), doc+".") {
			close(entered)
			<-release
		}
		return f.Sync()
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.Session(t.Context(), a.SessionRef)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("A did not reach document sync: %v", err)
	case <-entered:
	}
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("recover A: %v", err)
		}
	}()
	// Only a deadlock guard. A remains inside the file sync until B finishes.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := store.AppendEvent(ctx, isolationAppend(b)); err != nil {
		t.Fatalf("append B while recovering A: %v", err)
	}
	peer := NewStore(Config{RootDir: store.rootDir})
	got, err := peer.LoadSession(ctx, session.LoadSessionRequest{SessionRef: b.SessionRef})
	if err != nil || len(got.Events) != 1 || got.Events[0].ID != "event-b" {
		t.Fatalf("read B while recovering A: %#v, %v", got, err)
	}
}

func TestSessionRecoveryScanAllowsPointAccess(t *testing.T) {
	t.Parallel()
	store, a, b := interruptedSessionAppend(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var scans atomic.Int64
	store.transactionRecoveryScan = func() {
		if scans.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.ListSessions(t.Context(), session.ListSessionsRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("listing did not enter scan: %v", err)
	case <-entered:
	}
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("list after scan: %v", err)
		}
		if n := scans.Load(); n != 1 {
			t.Errorf("successful B append forced %d scans, want one", n)
		}
		checkIsolatedEvent(t, store, a)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := store.AppendEvent(ctx, isolationAppend(b)); err != nil {
		t.Fatalf("append B during recovery scan: %v", err)
	}
}

// The scanner has already enumerated the root when it stops in A. A new
// workspace created during the pause must not lose its only recovery signal.
func TestSessionRecoveryListingRechecksConcurrentCreation(t *testing.T) {
	t.Parallel()
	store, a, _ := interruptedSessionAppend(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store.transactionFault = func(phase string) error {
		if phase == "after_event_log" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return nil
	}
	var list session.SessionList
	done := make(chan error, 1)
	go func() {
		var err error
		list, err = store.ListSessions(t.Context(), session.ListSessionsRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("listing did not reach A: %v", err)
	case <-entered:
	}
	peer := NewStore(Config{RootDir: store.rootDir})
	peer.transactionFault = func(phase string) error {
		if phase == "after_commit" {
			return errors.New("interrupted creation")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	created, createErr := peer.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis", UserID: "user", PreferredSessionID: "unindexed",
		Workspace: session.WorkspaceRef{Key: "another-workspace"}, Title: "original",
	})
	close(release)
	err := <-done
	if !session.IsCommitted(createErr) || created.SessionID != "unindexed" {
		t.Fatalf("concurrent creation: %#v, %v", created, createErr)
	}
	if err != nil || len(list.Sessions) != 3 {
		t.Fatalf("listing after concurrent creation: %#v, %v", list, err)
	}
	if got, err := store.Session(t.Context(), created.SessionRef); err != nil || got.Title != "original" {
		t.Fatalf("original creation: %#v, %v", got, err)
	}
	checkIsolatedEvent(t, store, a)
}

func TestSessionRecoveryProcessExit(t *testing.T) {
	const child = "CAELIS_TEST_SESSION_RECOVERY_CHILD"
	if os.Getenv(child) == "1" {
		store := NewStore(Config{RootDir: os.Args[len(os.Args)-1]})
		store.transactionFault = func(phase string) error {
			if phase == "after_event_log" {
				fmt.Println("recovering")
				// End the process without running any deferred unlocks.
				if _, err := os.Stdin.Read(make([]byte, 1)); err == nil {
					os.Exit(17)
				}
			}
			return nil
		}
		_, err := store.Session(t.Context(), session.SessionRef{SessionID: "日报"})
		t.Fatalf("child did not exit during recovery: %v", err)
	}
	t.Parallel()
	store, daily, weekly := reportSessions(t)
	a := startReport(t, store, daily)
	b := startReport(t, store, weekly)
	interruptAppend(t, store, a)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionRecoveryProcessExit$", "--", store.rootDir)
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.Stderr = os.Stderr
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	exit, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(ready).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "recovering" {
		t.Fatalf("child recovery barrier: %q, %v", line, err)
	}
	// The child stays inside A until the explicit exit signal. A competing
	// access must honor cancellation without publishing its partial history.
	waiter, stop := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stop()
	if _, err := store.LoadSession(waiter, session.LoadSessionRequest{SessionRef: a.SessionRef}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read of in-flight A: %v", err)
	}
	// Both IDs end in the same filename component. B must replay its own
	// WAL before the child releases A, even in a different process.
	interruptAppend(t, store, b)
	loaded, err := store.LoadSession(ctx, session.LoadSessionRequest{SessionRef: b.SessionRef})
	if err != nil || len(loaded.Events) != 1 || loaded.Events[0].ID != "event-"+b.SessionID {
		t.Fatalf("load B while child owns A: %#v, %v", loaded, err)
	}
	if _, err := exit.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var status *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &status) || status.ExitCode() != 17 {
		t.Fatalf("child exit: %v", err)
	}
	reopened := NewStore(Config{RootDir: store.rootDir})
	checkIsolatedEvent(t, reopened, a)
	checkIsolatedEvent(t, reopened, b)
	if _, err := os.Stat(transactionPath(store.newDocumentPath(a))); !os.IsNotExist(err) {
		t.Fatalf("recovered A WAL still present: %v", err)
	}
}

func TestSessionRecoveryIndexFailureDoesNotCommitNewRequest(t *testing.T) {
	t.Parallel()
	store, a, _ := interruptedSessionAppend(t)
	fault := errors.New("sync recovered index")
	store.durability.syncDirectory = func(path string) error {
		if path == store.rootDir {
			return fault
		}
		return syncDir(path)
	}
	got, err := store.StartSession(t.Context(), session.StartSessionRequest{
		AppName: "caelis", UserID: "user", PreferredSessionID: a.SessionID,
	})
	if !errors.Is(err, fault) || session.IsCommitted(err) || got.SessionID != "" {
		t.Fatalf("failed recovery reported a new commit: %#v, %v", got, err)
	}
	checkIsolatedEvent(t, NewStore(Config{RootDir: store.rootDir}), a)
}
