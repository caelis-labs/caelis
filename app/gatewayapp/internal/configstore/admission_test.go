package configstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"os"
)

func TestAdmissionSnapshotSerializesCrossInstanceRevocation(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	saved, err := store.CompareAndSave(t.Context(), AppConfig{})
	if err != nil {
		t.Fatal(err)
	}
	current, release, err := store.ReadForAdmission(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := New(root).CompareAndSave(ctx, current); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer passed unconsumed admission boundary: %v", err)
	}
	release()
	release = nil
	if _, err := New(root).CompareAndSave(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionMigratesBeforeConsumingAndReleasesOnFailure(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	original := []byte(`{"schema_version":1,"runtime":{"approval_mode":"manual"}}`)
	if err := os.WriteFile(store.Path(), original, 0o600); err != nil {
		t.Fatal(err)
	}
	doc, release, err := store.ReadForAdmission(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release()
	if doc.ConfigurationRevision != 1 || doc.Runtime.ApprovalMode != "manual" {
		t.Fatalf("unexpected admission snapshot %+v", doc)
	}
	if raw, err := os.ReadFile(store.Path() + ".v1.bak"); err != nil || string(raw) != string(original) {
		t.Fatalf("migration backup = %s, %v", raw, err)
	}
	if err := os.WriteFile(store.Path(), []byte(`{"schema_version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, release, err := store.ReadForAdmission(t.Context()); err == nil || release != nil {
		t.Fatal("unsupported config admitted")
	}
	if err := os.WriteFile(store.Path(), []byte(`{"schema_version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, release, err = New(root).ReadForAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
