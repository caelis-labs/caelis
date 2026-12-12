// Package history provides Control replay indexes and bounded display
// projections. Source records remain authoritative for history and model context.
package history

import (
	"sort"
	"sync"
)

const DefaultTurns = 16
const MaxTurns = 64

// Index is guarded by its caller's source lock. High is the first unread source
// position. Positions can be spool offsets or sequence boundaries. First
// appearances and returns to an earlier Turn are each kept in source order.
type Index struct {
	High    uint64
	starts  []uint64
	byID    map[string]uint64
	returns []turnReturn
	last    string
}

type turnReturn struct {
	position uint64
	first    uint64
}

// Observe indexes a record at position. Empty identities are attached to the
// surrounding history, never guessed into synthetic Turns.
func (i *Index) Observe(position uint64, id string) {
	if id == "" || id == i.last {
		return
	}
	if i.byID == nil {
		i.byID = make(map[string]uint64)
	}
	if first, seen := i.byID[id]; seen {
		i.returns = append(i.returns, turnReturn{position: position, first: first})
	} else {
		i.byID[id] = position
		i.starts = append(i.starts, position)
	}
	i.last = id
}

// Start returns a complete-Turn suffix strictly before before. If a Turn
// interleaves with another, the window expands to retain its entire prefix.
// Reads at an older boundary are unaffected by later appended observations.
func (i *Index) Start(before uint64, count int) uint64 {
	if count <= 0 {
		return 0
	}
	count = min(count, MaxTurns)
	end := sort.Search(len(i.starts), func(n int) bool { return i.starts[n] >= before })
	if end <= count {
		return 0
	}
	start := i.starts[end-count]
	// Only a return inside the window can pull its left edge back. Walk
	// backwards so an expansion includes any earlier interleavings it reveals.
	limit := sort.Search(len(i.returns), func(n int) bool { return i.returns[n].position >= before })
	for n := limit - 1; n >= 0 && i.returns[n].position >= start; n-- {
		start = min(start, i.returns[n].first)
	}
	return start
}

// Entry serializes incremental indexing for one immutable source incarnation.
type Entry struct {
	sync.Mutex
	Index Index
}

// Cache bounds rebuildable in-memory indexes across independently owned Tasks.
// Eviction cannot invalidate issued tokens: a reader can reconstruct the index.
type Cache struct {
	mu      sync.Mutex
	entries map[string]*Entry
	order   []string
}

func (c *Cache) Get(key string) *Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		return e
	}
	if c.entries == nil {
		c.entries = map[string]*Entry{}
	}
	if len(c.order) >= 32 {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
	e := &Entry{}
	c.entries[key] = e
	c.order = append(c.order, key)
	return e
}
