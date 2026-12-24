package memory

import (
	"context"
	"errors"
	"io"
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
