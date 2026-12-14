package appserver

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type stalledFeedCheckpoint struct {
	*checkpointPageReader
	entered chan struct{}
	release chan struct{}
	opens   atomic.Int32
}

func (r *stalledFeedCheckpoint) EventCheckpoint(ctx context.Context, ref session.SessionRef) (session.EventCheckpoint, error) {
	if ref.SessionID == "blocked" {
		if r.opens.Add(1) == 1 {
			close(r.entered)
		}
		select {
		case <-ctx.Done():
			return session.EventCheckpoint{}, ctx.Err()
		case <-r.release:
		}
	}
	return r.checkpointPageReader.EventCheckpoint(ctx, ref)
}

func TestFeedRegistryStalledCheckpointIsLocalToSession(t *testing.T) {
	t.Parallel()
	reader := &stalledFeedCheckpoint{checkpointPageReader: &checkpointPageReader{}, entered: make(chan struct{}), release: make(chan struct{})}
	codec, err := NewCursorCodec(CursorCodecConfig{Secret: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	registry := newTestFeedRegistry(t, FeedRegistryConfig{CursorCodec: codec, Reader: reader}).(FeedRegistryLifecycle)
	defer registry.Close()
	release := sync.OnceFunc(func() { close(reader.release) })
	defer release()

	type response struct {
		feed SessionFeed
		err  error
	}
	open := func(id string) <-chan response {
		out := make(chan response, 1)
		go func() {
			feed, err := registry.Session(session.SessionRef{SessionID: id})
			out <- response{feed, err}
		}()
		return out
	}
	await := func(ch <-chan response) SessionFeed {
		t.Helper()
		select {
		case got := <-ch:
			if got.err != nil || got.feed == nil {
				t.Fatalf("open feed: %v", got.err)
			}
			return got.feed
		case <-time.After(2 * time.Second):
			t.Fatal("Session lookup waited for another Session's checkpoint")
			return nil
		}
	}
	warm := await(open("warm"))
	first := open("blocked")
	select {
	case <-reader.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("checkpoint not reached")
	}
	second := open("blocked")
	if await(open("warm")) != warm {
		t.Fatal("existing feed replaced")
	}
	cold := await(open("cold"))
	if cold == warm {
		t.Fatal("different Sessions share a feed")
	}
	release()
	if await(first) != await(second) || reader.opens.Load() != 1 {
		t.Fatal("same Session acquired two feed owners")
	}
}
