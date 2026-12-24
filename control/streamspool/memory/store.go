// Package memory stores transient Control records in bounded process-local windows.
package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/control/streamspool"
)

// Config limits retained record data and concurrent resources. Zero uses defaults.
type Config struct {
	MaxBytes, MaxStreamBytes                        int
	MaxRecordBytes, MaxRegistrations, MaxPartitions int
}

// Store serializes only window mutations. Readers never wait for data under mu.
type Store struct {
	mu                     sync.Mutex
	cfg                    Config
	epoch                  streamspool.Epoch
	parts                  map[streamspool.Key]*window
	current                map[streamspool.LogicalKey]*window
	used, writers, readers int
	closed                 bool
}

type window struct {
	s                        *Store
	key                      streamspool.Key
	bounds                   streamspool.Bounds
	records                  []streamspool.Record
	size, readers, discarded int
	changed                  chan struct{}
	updated                  time.Time
	published, removed       bool
}

// New creates a new epoch independent of every previous Host.
func New(ctx context.Context, c Config) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 128 << 20
	}
	if c.MaxStreamBytes == 0 {
		c.MaxStreamBytes = 64 << 20
	}
	if c.MaxRecordBytes == 0 {
		c.MaxRecordBytes = 4 << 20
	}
	if c.MaxRegistrations == 0 {
		c.MaxRegistrations = 4096
	}
	if c.MaxPartitions == 0 {
		c.MaxPartitions = 16384
	}
	s := &Store{cfg: c, parts: make(map[streamspool.Key]*window), current: make(map[streamspool.LogicalKey]*window)}
	_, err := rand.Read(s.epoch[:])
	return s, err
}

func (w *window) active() bool {
	return w.bounds.State == streamspool.StatePending || w.bounds.State == streamspool.StateOpen
}
func (w *window) signal() {
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
}
func (w *window) finish(state streamspool.State) {
	if w.active() {
		w.s.writers--
		w.bounds.State = state
		w.updated = time.Now()
		w.signal()
		if !w.published {
			w.s.retire(w)
		}
	}
}
func (s *Store) drop(w *window) {
	w.finish(streamspool.StateSealed)
	if w.published {
		s.retire(w)
	}
}
func (s *Store) retire(w *window) {
	if s.current[w.key.LogicalKey] == w {
		delete(s.current, w.key.LogicalKey)
	}
	w.removed = true
	if w.readers == 0 {
		delete(s.parts, w.key)
		s.used -= w.size
		w.size = 0
		w.records = nil
	}
}

// Register reserves one producer. At capacity only unleased terminal windows can be recycled.
func (s *Store) Register(ctx context.Context, k streamspool.LogicalKey, o streamspool.WriterOptions) (streamspool.Writer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !k.Namespace.Valid() || k.Digest == (streamspool.Digest{}) {
		return nil, streamspool.ErrUnavailable
	}
	key := streamspool.Key{LogicalKey: k, Epoch: s.epoch}
	if _, err := rand.Read(key.Incarnation[:]); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, streamspool.ErrClosed
	}
	if !o.Unpublished && s.current[k] != nil {
		return nil, streamspool.ErrInUse
	}
	if s.writers >= s.cfg.MaxRegistrations {
		return nil, streamspool.ErrLimit
	}
	if len(s.parts) >= s.cfg.MaxPartitions {
		var oldest *window
		for _, p := range s.parts {
			if p.published && !p.active() && p.readers == 0 && (oldest == nil || p.updated.Before(oldest.updated)) {
				oldest = p
			}
		}
		if oldest == nil {
			return nil, streamspool.ErrLimit
		}
		s.drop(oldest)
	}
	w := &window{s: s, key: key, published: !o.Unpublished, bounds: streamspool.Bounds{State: streamspool.StatePending, OriginComplete: o.OriginComplete, Partial: o.Partial}}
	s.parts[key] = w
	s.writers++
	if w.published {
		s.current[k] = w
	}
	return w, nil
}

// Publish replaces the resolved window atomically and lets existing readers drain.
func (s *Store) Publish(ctx context.Context, key streamspool.Key) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	w := s.parts[key]
	if w == nil || !w.active() || w.bounds.Low != 0 {
		return streamspool.ErrUnavailable
	}
	if prev := s.current[key.LogicalKey]; prev != nil && prev != w {
		prev.finish(streamspool.StateSealed)
	}
	s.current[key.LogicalKey] = w
	w.published = true
	return nil
}

// Resolve returns the currently published incarnation.
func (s *Store) Resolve(ctx context.Context, k streamspool.LogicalKey) (streamspool.Key, streamspool.Bounds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.current[k]; w != nil {
		return w.key, w.bounds, ctx.Err()
	}
	return streamspool.Key{}, streamspool.Bounds{}, streamspool.ErrNotFound
}

// Bounds reports the retained half-open offset range.
func (s *Store) Bounds(ctx context.Context, k streamspool.Key) (streamspool.Bounds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.parts[k]; w != nil && !w.removed {
		return w.bounds, ctx.Err()
	}
	return streamspool.Bounds{}, streamspool.ErrNotFound
}

// Remove retires a partition without revoking an existing reader lease.
func (s *Store) Remove(ctx context.Context, k streamspool.Key) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w := s.parts[k]; w != nil {
		s.drop(w)
	}
	return nil
}

// Close releases retained payloads and wakes blocked readers.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, w := range s.parts {
		w.finish(streamspool.StateStoreClosed)
		w.records = nil
		w.size = 0
	}
	clear(s.parts)
	clear(s.current)
	s.used = 0
	return nil
}

func (w *window) Key() streamspool.Key { return w.key }
func (w *window) Bounds(ctx context.Context) (streamspool.Bounds, error) {
	return w.s.Bounds(ctx, w.key)
}
func (w *window) end(ctx context.Context, state streamspool.State) error {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if state == streamspool.StateEmptyTerminal && w.bounds.High != 0 {
		return streamspool.ErrInUse
	}
	w.finish(state)
	return nil
}
func (w *window) FinishEmpty(ctx context.Context) error {
	return w.end(ctx, streamspool.StateEmptyTerminal)
}
func (w *window) Seal(ctx context.Context) error       { return w.end(ctx, streamspool.StateSealed) }
func (w *window) Invalidate(ctx context.Context) error { return w.end(ctx, streamspool.StatePoisoned) }
func (w *window) Close() error                         { return w.Seal(context.Background()) }

func (w *window) Append(ctx context.Context, t uint16, at time.Time, data []byte) (streamspool.Offset, error) {
	return w.AppendBatch(ctx, []streamspool.Record{{Type: t, OccurredAt: at, Payload: data}})
}

// Charge also for record metadata so tiny or empty deltas cannot grow without bound.
func charge(r streamspool.Record) int { return len(r.Payload) + 128 }
func (w *window) trim(n int) {
	for w.size > n && len(w.records) > 0 {
		cost := charge(w.records[0])
		w.records[0] = streamspool.Record{}
		w.records = w.records[1:]
		w.discarded++
		w.size -= cost
		w.s.used -= cost
		w.bounds.Low++
	}
	if len(w.records) == 0 {
		w.records = nil
		w.discarded = 0
	} else if w.discarded >= 256 && w.discarded >= 3*len(w.records) {
		// Zeroing payloads does not release the backing array. Copy only
		// after substantial shrinkage to amortize this across evictions.
		w.records = slices.Clone(w.records)
		w.discarded = 0
	}
}
func (w *window) AppendBatch(ctx context.Context, rs []streamspool.Record) (streamspool.Offset, error) {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !w.active() {
		return 0, streamspool.ErrClosed
	}
	start := w.bounds.High
	for _, r := range rs {
		n := charge(r)
		if len(r.Payload) > s.cfg.MaxRecordBytes || n > s.cfg.MaxStreamBytes || n > s.cfg.MaxBytes || (!w.published && w.size+n > s.cfg.MaxStreamBytes) {
			w.finish(streamspool.StatePoisoned)
			return start, streamspool.ErrLimit
		}
		w.trim(s.cfg.MaxStreamBytes - n)
		for s.used+n > s.cfg.MaxBytes {
			var oldest *window
			for _, p := range s.parts {
				if p != w && p.published && p.size > 0 && (oldest == nil || p.updated.Before(oldest.updated)) {
					oldest = p
				}
			}
			if oldest == nil {
				if !w.published || s.used-w.size+n > s.cfg.MaxBytes {
					w.finish(streamspool.StatePoisoned)
					return start, streamspool.ErrLimit
				}
				oldest = w
			}
			oldest.trim(max(0, oldest.size-max(s.used+n-s.cfg.MaxBytes, oldest.size/8)))
		}
		r.Offset = w.bounds.High
		r.Payload = bytes.Clone(r.Payload)
		if len(w.records) == cap(w.records) {
			w.discarded = 0
		}
		w.records = append(w.records, r)
		w.bounds.High++
		w.size += n
		s.used += n
		w.bounds.State = streamspool.StateOpen
	}
	w.updated = time.Now()
	w.signal()
	return start, nil
}

type reader struct {
	w      *window
	pos    streamspool.Offset
	done   chan struct{}
	closed bool
}

// Reader starts at the next expected offset, without scanning preceding records.
func (s *Store) Reader(ctx context.Context, k streamspool.Key, pos streamspool.Offset) (streamspool.Reader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := s.parts[k]
	if w == nil || w.removed {
		return nil, streamspool.ErrNotFound
	}
	if pos < w.bounds.Low || pos > w.bounds.High {
		return nil, streamspool.ErrExpired
	}
	if s.readers >= 8192 || w.readers >= 64 {
		return nil, streamspool.ErrLimit
	}
	s.readers++
	w.readers++
	return &reader{w: w, pos: pos, done: make(chan struct{})}, nil
}
func (r *reader) Key() streamspool.Key { return r.w.key }
func (r *reader) Close() error {
	w := r.w
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.done)
		w.readers--
		s.readers--
		if w.removed {
			s.retire(w)
		}
	}
	return nil
}
func (r *reader) Next(ctx context.Context) (streamspool.Record, error) {
	w := r.w
	s := w.s
	for {
		if err := ctx.Err(); err != nil {
			return streamspool.Record{}, err
		}
		s.mu.Lock()
		var err error
		switch {
		case s.closed || r.closed:
			err = streamspool.ErrClosed
		case r.pos < w.bounds.Low:
			err = streamspool.ErrExpired
		case w.bounds.State == streamspool.StatePoisoned:
			err = streamspool.ErrUnavailable
		case r.pos < w.bounds.High:
			record := w.records[r.pos-w.bounds.Low]
			r.pos++
			s.mu.Unlock()
			record.Payload = bytes.Clone(record.Payload)
			return record, nil
		case w.active():
			if w.changed == nil {
				w.changed = make(chan struct{})
			}
			changed := w.changed
			s.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-r.done:
			case <-changed:
			}
			continue
		case w.bounds.State == streamspool.StateEmptyTerminal:
			err = streamspool.ErrEmptyTerminal
		default:
			err = io.EOF
		}
		s.mu.Unlock()
		return streamspool.Record{}, err
	}
}
