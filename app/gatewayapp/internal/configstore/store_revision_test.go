package configstore

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/platform/filelock"
)

func TestStoreCompareAndSaveAllowsOneCrossInstanceWriter(t *testing.T) {
	root := t.TempDir()
	seed := New(root)
	if _, err := seed.CompareAndSave(t.Context(), AppConfig{}); err != nil {
		t.Fatal(err)
	}
	base, err := New(root).Load()
	if err != nil || base.ConfigurationRevision != 1 {
		t.Fatalf("first persisted revision = %d, %v, want 1", base.ConfigurationRevision, err)
	}

	type result struct {
		doc AppConfig
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, mode := range []string{"manual", "auto-review"} {
		go func(mode string) {
			candidate := base
			candidate.Runtime.ApprovalMode = mode
			ready.Done()
			<-start
			saved, saveErr := New(root).CompareAndSave(context.Background(), candidate)
			results <- result{doc: saved, err: saveErr}
		}(mode)
	}
	ready.Wait()
	close(start)

	committed := 0
	conflicted := 0
	for range 2 {
		result := <-results
		switch {
		case result.err == nil:
			committed++
			if result.doc.ConfigurationRevision != 2 {
				t.Fatalf("committed revision = %d, want 2", result.doc.ConfigurationRevision)
			}
		case errors.Is(result.err, ErrConfigurationRevisionConflict):
			conflicted++
		default:
			t.Fatalf("CompareAndSave() error = %v", result.err)
		}
	}
	if committed != 1 || conflicted != 1 {
		t.Fatalf("committed/conflicted = %d/%d, want 1/1", committed, conflicted)
	}
	current, err := seed.Load()
	if err != nil {
		t.Fatal(err)
	}
	if current.ConfigurationRevision != 2 {
		t.Fatalf("persisted revision = %d, want 2", current.ConfigurationRevision)
	}
}

func TestStoreCompareAndSaveReturnsCommittedRevisionAfterDurabilityFault(t *testing.T) {
	fault := errors.New("directory fsync failed")
	store := New(t.TempDir())
	store.WriteOps.FsyncDir = func(string) error { return fault }
	saved, err := store.CompareAndSave(context.Background(), AppConfig{})
	if !errors.Is(err, fault) || !WriteCommitted(err) {
		t.Fatalf("CompareAndSave() error = %v, want committed %v", err, fault)
	}
	if saved.ConfigurationRevision != 1 {
		t.Fatalf("returned revision = %d, want 1", saved.ConfigurationRevision)
	}
	store.WriteOps = AtomicWriteOps{}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ConfigurationRevision != 1 {
		t.Fatalf("persisted revision = %d, want 1", loaded.ConfigurationRevision)
	}
	if _, err := store.CompareAndSave(context.Background(), AppConfig{}); !errors.Is(err, ErrConfigurationRevisionConflict) {
		t.Fatalf("retry error = %v, want revision conflict", err)
	}
}

func TestStoreCompareAndSaveRejectsPreCanceledRequestWithoutWriting(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := store.CompareAndSave(ctx, AppConfig{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("CompareAndSave() error = %v, want context canceled", err)
	}
	loaded, err := New(root).Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ConfigurationRevision != 0 {
		t.Fatalf("persisted revision = %d, want 0", loaded.ConfigurationRevision)
	}
}

func TestStoreLegacyLoadContextHonorsMigrationFileLockDeadline(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	if err := os.WriteFile(store.Path(), []byte(`{"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(context.Background(), store.Path()+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := New(root).LoadContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LoadContext() error = %v, want deadline exceeded", err)
	}
}

func TestStoreReadersSeeLastCommitWhileWritersSerialize(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	if _, err := store.CompareAndSave(t.Context(), AppConfig{Runtime: RuntimeConfig{ApprovalMode: "manual"}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	store.WriteOps.SyncFile = func(file *os.File) error {
		close(entered)
		<-release
		return file.Sync()
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.CompareAndSave(t.Context(), AppConfig{ConfigurationRevision: 1})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("writer finished before sync: %v", err)
	}

	for _, reader := range []*Store{store, New(root)} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		got, err := reader.LoadContext(ctx)
		cancel()
		if err != nil || got.ConfigurationRevision != 1 || got.Runtime.ApprovalMode != "manual" {
			t.Fatalf("LoadContext() = %#v, %v, want complete revision 1", got, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := store.CompareAndSave(ctx, AppConfig{ConfigurationRevision: 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent writer = %v, want deadline exceeded", err)
	}
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load(); err != nil || got.ConfigurationRevision != 2 {
		t.Fatalf("Load() after sync = %#v, %v, want revision 2", got, err)
	}
}
