package appserver

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/streamspool"
)

// feedRegistry owns at most one broker for each Session ID.
type feedRegistry struct {
	config FeedRegistryConfig
	mu     sync.Mutex
	feeds  map[string]*feedEntry
	closed bool
}

// Release the registry mutex before calling the Session store or spool.
// Concurrent opens and permanent cleanup wait only on their own Session.
// Closing ready publishes both the broker and its initialization error.
type feedEntry struct {
	ready  chan struct{}
	broker *FeedBroker
	err    error
}

// FeedRegistryConfig provides the authoritative reader and optional spool.
type FeedRegistryConfig struct {
	Reader      session.PagedReader
	Spool       streamspool.Store
	CursorCodec *CursorCodec
	Now         func() time.Time
}

// NewFeedRegistry creates a Host's Session feed registry.
func NewFeedRegistry(config FeedRegistryConfig) (FeedRegistryLifecycle, error) {
	if config.CursorCodec == nil {
		return nil, errors.New("controlclient: feed registry cursor codec is required")
	}
	return &feedRegistry{config: config, feeds: map[string]*feedEntry{}}, nil
}

func (r *feedRegistry) Session(ref session.SessionRef) (SessionFeed, error) {
	if r == nil {
		return nil, errors.New("controlclient: nil feed registry")
	}
	ref = session.NormalizeSessionRef(ref)
	if strings.TrimSpace(ref.SessionID) == "" {
		return nil, errors.New("controlclient: session id is required")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("controlclient: feed registry is closed")
	}
	entry := r.feeds[ref.SessionID]
	if entry == nil {
		entry = &feedEntry{ready: make(chan struct{})}
		r.feeds[ref.SessionID] = entry
		r.mu.Unlock()

		broker, retain, err := r.open(ref)
		r.mu.Lock()
		if !retain {
			delete(r.feeds, ref.SessionID)
		}
		if err == nil && r.closed {
			// Close has captured this entry and will release its writer.
			err = errors.New("controlclient: feed registry is closed")
		}
		entry.broker, entry.err = broker, err
		close(entry.ready)
		r.mu.Unlock()
	} else {
		r.mu.Unlock()
		<-entry.ready
	}
	if entry.err != nil {
		return nil, entry.err
	}
	return entry.broker, nil
}

func (r *feedRegistry) open(ref session.SessionRef) (*FeedBroker, bool, error) {
	if stateReader, ok := r.config.Reader.(session.StateReader); ok {
		closed, err := IsSessionClosed(context.Background(), stateReader, ref)
		if err != nil {
			return nil, false, err
		}
		if closed {
			// Closed Sessions remain canonically readable, but they never allocate
			// another process-lifetime writer or registry entry.
			broker, err := NewFeedBroker(FeedBrokerConfig{
				SessionRef: ref, Reader: r.config.Reader, CursorCodec: r.config.CursorCodec, Now: r.config.Now,
			})
			if err != nil {
				return nil, false, err
			}
			if err := broker.Seal(context.Background()); err != nil {
				_ = broker.Close()
				return nil, false, err
			}
			return broker, false, nil
		}
	}
	broker, err := NewFeedBroker(FeedBrokerConfig{
		SessionRef: ref, Reader: r.config.Reader, Spool: r.config.Spool,
		CursorCodec: r.config.CursorCodec, Now: r.config.Now,
	})
	return broker, err == nil, err
}

// CloseSession removes one permanently closed Session from the live registry.
// Prime captures the final durable lifecycle fact before Seal lets current
// readers drain to EOF; a later read of the closed Session is finite and uses
// canonical replay without allocating a spool writer.
func (r *feedRegistry) CloseSession(ctx context.Context, ref session.SessionRef) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ref = session.NormalizeSessionRef(ref)
	if strings.TrimSpace(ref.SessionID) == "" {
		return errors.New("controlclient: session id is required")
	}
	r.mu.Lock()
	entry := r.feeds[ref.SessionID]
	r.mu.Unlock()
	if entry == nil {
		return nil
	}
	// An in-flight registration can still acquire a writer. Even a cancelled
	// cleanup must seal it before forgetting the permanently closed Session.
	<-entry.ready
	if entry.broker == nil {
		return nil
	}
	primeErr := entry.broker.Prime(ctx)
	sealErr := entry.broker.Seal(ctx)
	if sealErr == nil {
		r.forget(ref.SessionID, entry)
	}
	return errors.Join(primeErr, sealErr)
}

func (r *feedRegistry) forget(id string, entry *feedEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.feeds[id] == entry {
		delete(r.feeds, id)
	}
}

// Close stops every live broker before the shared spool Store closes.
func (r *feedRegistry) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	feeds := maps.Clone(r.feeds)
	r.mu.Unlock()
	var joined error
	for id, entry := range feeds {
		<-entry.ready
		if err := entry.broker.Close(); err != nil {
			joined = errors.Join(joined, err)
		} else {
			r.forget(id, entry)
		}
	}
	return joined
}
