package streamspool_test

import (
	"github.com/caelis-labs/caelis/control/streamspool"
	spoolmemory "github.com/caelis-labs/caelis/control/streamspool/memory"
	"testing"
	"time"
)

func BenchmarkWindow(b *testing.B) {
	ctx := b.Context()
	s, err := spoolmemory.New(ctx, spoolmemory.Config{})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	w, err := s.Register(ctx, streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings("fixture")}, streamspool.WriterOptions{OriginComplete: true})
	if err != nil {
		b.Fatal(err)
	}
	p := make([]byte, 256)
	b.ResetTimer()
	for range b.N {
		start := streamspool.Offset(0)
		for i := range 8192 {
			pos, e := w.Append(ctx, 1, time.Time{}, p)
			if e != nil {
				b.Fatal(e)
			}
			if i == 0 {
				start = pos
			}
		}
		for page := range 32 {
			r, e := s.Reader(ctx, w.Key(), start+streamspool.Offset(page*256))
			if e != nil {
				b.Fatal(e)
			}
			for range 256 {
				if _, e = r.Next(ctx); e != nil {
					b.Fatal(e)
				}
			}
			r.Close()
		}
	}
}
