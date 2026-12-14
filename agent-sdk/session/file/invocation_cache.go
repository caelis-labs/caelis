package file

import (
	"context"
	"os"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// A validated append index can outlive the decoded full log. Keep the
// most recent model source by physical record, never by caller-supplied
// Event ID. The index owns the file identity and validated prefix. A new
// index starts cold, even when replacement bytes reuse IDs and offsets.
type invocationCache struct {
	events   map[eventAppendRecord]*session.Event
	size     int64
	lastUsed uint64
}

// Borrow spare capacity without displacing a peer to grow beyond one
// normal share. No compact index may retain more than half the budget.
// Other Sessions can publish while this read is in progress, so the Store
// enforces the aggregate limit again when publishing the finished window.
func (s *Store) invocationBudget(index *eventAppendIndex) (*invocationCache, int64) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	limit := s.eventLogCacheLimitBytes()
	free := limit - s.eventLogCacheBytes
	for _, peer := range s.eventAppendIndexes {
		if peer != index && peer.window != nil {
			free -= peer.window.size
		}
	}
	return index.window, min(limit/2, max(limit/maxEventLogCaches, free))
}

// Select in reverse source order, but read missing records in file order.
// One oversized result must not displace the surrounding conversation.
func recentInvocationRecords(locations []sourceLocation, limit int64) invocationCache {
	var c invocationCache
	for i := len(locations) - 1; i >= 0; i-- {
		r := locations[i].record
		if int64(r.length) > limit-c.size {
			continue
		}
		if c.events == nil {
			c.events = make(map[eventAppendRecord]*session.Event)
		}
		c.size += int64(r.length)
		c.events[r] = nil
	}
	return c
}

func (s *Store) indexedInvocationEvents(ctx context.Context, path string, index *eventAppendIndex, locations []sourceLocation) ([]*session.Event, error) {
	prior, limit := s.invocationBudget(index)
	next := recentInvocationRecords(locations, limit)
	out := make([]*session.Event, len(locations))
	var f *os.File
	for i, item := range locations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var e *session.Event
		if prior != nil {
			e = prior.events[item.record]
		}
		if e == nil {
			var err error
			if f == nil {
				f, err = os.Open(eventLogPath(path))
				if err != nil {
					return nil, err
				}
				defer f.Close()
			}
			e, err = readIndexedEvent(f, item.record)
			if err != nil {
				return nil, err
			}
		}
		if _, keep := next.events[item.record]; keep {
			next.events[item.record] = e
		}
		out[i] = session.CanonicalizeEvent(e)
	}
	// Never change a map after publication. The caller receives detached
	// events, and a cancelled or interrupted read cannot publish a partial cut.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.publishInvocationCache(eventLogPath(path), index, &next)
	return out, nil
}

func (s *Store) publishInvocationCache(log string, index *eventAppendIndex, next *invocationCache) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.eventAppendIndexes[log] != index {
		return
	}
	if next.events == nil {
		index.window = nil
	} else {
		s.eventLogCacheClock++
		next.lastUsed = s.eventLogCacheClock
		index.window = next
		s.trimDecodedLocked()
	}
}
