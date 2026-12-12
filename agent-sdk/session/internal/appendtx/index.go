package appendtx

import (
	"maps"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// Index maps durable identities to immutable events or file locations. Its
// zero value is empty. Only add committed records, never a proposed batch.
type Index[T comparable] struct {
	byID, byKey map[string]T
	keyBytes    int64
	LastSeq     uint64
}

// Add advances the index over a committed event in log order.
func (i *Index[T]) Add(event *session.Event, record T) {
	if event == nil {
		return
	}
	if i.byID == nil {
		i.byID, i.byKey = make(map[string]T), make(map[string]T)
	}
	if id := strings.TrimSpace(event.ID); id != "" {
		if _, exists := i.byID[id]; !exists {
			i.keyBytes += int64(len(id))
		}
		i.byID[id] = record
	}
	if key := strings.TrimSpace(event.IdempotencyKey); key != "" {
		if _, exists := i.byKey[key]; !exists {
			i.keyBytes += int64(len(key))
		}
		i.byKey[key] = record
	}
	i.LastSeq = max(i.LastSeq, event.Seq)
}

// Clone isolates the maps before extending an immutable file snapshot.
func (i Index[T]) Clone() Index[T] {
	i.byID, i.byKey = maps.Clone(i.byID), maps.Clone(i.byKey)
	return i
}

// Bytes accounts for retained keys and the Store's per-entry cost.
func (i Index[T]) Bytes(entryBytes int64) int64 {
	return i.keyBytes + int64(len(i.byID)+len(i.byKey))*entryBytes
}

// ByID looks up an exact durable event ID.
func (i Index[T]) ByID(id string) (T, bool) {
	record, ok := i.byID[id]
	return record, ok
}

// Matches returns each record that may participate in deduplication once.
func (i Index[T]) Matches(incoming []*session.Event) []T {
	var matches []T
	seen := make(map[T]bool)
	for _, event := range incoming {
		if event == nil {
			continue
		}
		if record, ok := i.byID[strings.TrimSpace(event.ID)]; ok && !seen[record] {
			seen[record] = true
			matches = append(matches, record)
		}
		if record, ok := i.byKey[strings.TrimSpace(event.IdempotencyKey)]; ok && !seen[record] {
			seen[record] = true
			matches = append(matches, record)
		}
	}
	return matches
}

// Allocator checks both the committed index and IDs reserved by Session in
// this batch. The committed map stays read-only even if preparation fails.
func (i Index[T]) Allocator(generate func() string) session.EventIDAllocator {
	return func(event *session.Event, reserved map[string]struct{}) {
		id := strings.TrimSpace(event.ID)
		for attempt := 0; ; attempt++ {
			_, committed := i.byID[id]
			_, used := reserved[id]
			if id != "" && !committed && !used {
				event.ID = id
				return
			}
			if generate != nil && attempt < 8 {
				if id = strings.TrimSpace(generate()); id != "" {
					continue
				}
			}
			id = sdkctx.NewID("event")
		}
	}
}
