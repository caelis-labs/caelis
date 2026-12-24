package memory

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/control/streamspool"
)

func TestWindowIndependentReadersAndPressure(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, Config{MaxBytes: 512, MaxStreamBytes: 384, MaxRecordBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("task")}
	w, err := s.Register(ctx, key, streamspool.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 64)
	write := func(w streamspool.Writer) {
		t.Helper()
		if _, err := w.Append(ctx, 1, time.Time{}, data); err != nil {
			t.Fatal(err)
		}
	}
	write(w)
	data[0] = 3
	open := func() streamspool.Reader {
		r, err := s.Reader(ctx, w.Key(), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	slow, fast := open(), open()
	rec, err := fast.Next(ctx)
	if err != nil || rec.Payload[0] != 0 {
		t.Fatal(rec, err)
	}
	write(w)
	write(w)
	if _, err = slow.Next(ctx); !errors.Is(err, streamspool.ErrExpired) {
		t.Fatal(err)
	}
	if rec, err = fast.Next(ctx); err != nil || rec.Offset != 1 {
		t.Fatal(rec, err)
	}
	key.Digest = streamspool.DigestStrings("other")
	other, err := s.Register(ctx, key, streamspool.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	write(other)
	write(other)
	if _, err = fast.Next(ctx); !errors.Is(err, streamspool.ErrExpired) {
		t.Fatal(err)
	}
	if _, err = other.Append(ctx, 1, time.Time{}, make([]byte, 65)); !errors.Is(err, streamspool.ErrLimit) {
		t.Fatal(err)
	}
}
func TestReplaceAndClose(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := streamspool.LogicalKey{Namespace: streamspool.NamespaceSession, Digest: streamspool.DigestStrings("s")}
	w, err := s.Register(ctx, key, streamspool.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Reader(ctx, w.Key(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = r.Next(stop); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	staged, err := s.Register(ctx, key, streamspool.WriterOptions{Unpublished: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Publish(ctx, staged.Key()); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	fresh, err := New(ctx, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if _, err = fresh.Bounds(ctx, staged.Key()); !errors.Is(err, streamspool.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestConcurrentPressureAndReaderCancellation(t *testing.T) {
	ctx := t.Context()
	const budget = 512 << 10
	s, err := New(ctx, Config{MaxBytes: budget, MaxStreamBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var wg sync.WaitGroup
	for i := range 16 {
		key := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings(string(rune('A' + i)))}
		if i%2 == 0 {
			key.Namespace = streamspool.NamespaceSession
		}
		w, err := s.Register(ctx, key, streamspool.WriterOptions{})
		if err != nil {
			t.Fatal(err)
		}
		rd, err := s.Reader(ctx, w.Key(), 0)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			defer rd.Close()
			defer w.Close()
			data := make([]byte, 1024)
			for range 1024 {
				if _, err := w.Append(ctx, 1, time.Time{}, data); err != nil {
					t.Error(err)
					return
				}
			}
			if _, err := rd.Next(ctx); !errors.Is(err, streamspool.ErrExpired) {
				t.Error("old cursor", err)
			}
		})
	}
	wg.Wait()
	if s.used > budget || s.readers != 0 || s.writers != 0 {
		t.Fatalf("used=%d readers=%d writers=%d", s.used, s.readers, s.writers)
	}
	t.Logf("charged=%d of %d", s.used, budget)
	if err := s.Close(); err != nil || s.used != 0 || len(s.parts) != 0 {
		t.Fatal("store retained memory", err)
	}
}

func TestPrivateWindowReleaseBudget(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, Config{MaxBytes: 512, MaxStreamBytes: 384, MaxRecordBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("task")}
	for i := range 12 {
		w, err := s.Register(ctx, key, streamspool.WriterOptions{Unpublished: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Append(ctx, 1, time.Time{}, []byte("stage")); err != nil {
			t.Fatal(err)
		}
		switch i % 3 {
		case 0:
			err = w.Close()
		case 1:
			err = w.Invalidate(ctx)
		case 2:
			_, err = w.Append(ctx, 1, time.Time{}, make([]byte, 65))
			if !errors.Is(err, streamspool.ErrLimit) {
				t.Fatal(err)
			}
			err = nil
		}
		if err != nil || len(s.parts) != 0 || s.used != 0 || s.writers != 0 {
			t.Fatalf("private window retained: %d bytes %v", s.used, err)
		}
	}
}

func TestWindowSmallSuffixReleasesLargeBacking(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("task")}
	writer, err := s.Register(ctx, key, streamspool.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.AppendBatch(ctx, make([]streamspool.Record, 4096)); err != nil {
		t.Fatal(err)
	}
	w := s.parts[writer.Key()]
	last := &w.records[4095]
	w.trim(128)
	if len(w.records) != 1 || w.records[0].Offset != 4095 || last == &w.records[0] {
		t.Fatal("small tail pins previous allocation")
	}
}
