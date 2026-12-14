package file

import (
	"context"
	"sync"
)

// contextMutex is a zero-value mutex whose acquisition can be cancelled.
// Request-scoped Store operations use LockContext so callers cannot be trapped
// behind unrelated local Store work.
type contextMutex struct {
	once  sync.Once
	token chan struct{}
}

func (m *contextMutex) init() {
	m.once.Do(func() {
		m.token = make(chan struct{}, 1)
		m.token <- struct{}{}
	})
}

func (m *contextMutex) LockContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.init()
	select {
	case <-m.token:
	case <-ctx.Done():
		return ctx.Err()
	}
	// A cancelled context and an available token are both selectable. Recheck
	// after acquisition so a pre-cancelled request can never win that race and
	// enter a durable Store mutation.
	if err := ctx.Err(); err != nil {
		m.token <- struct{}{}
		return err
	}
	return nil
}

func (m *contextMutex) Unlock() {
	m.init()
	m.token <- struct{}{}
}

// sessionLocks queues in-process waiters without polling the OS or keeping
// an entry for every Session the Host has ever opened.
type sessionLocks struct {
	mu      sync.Mutex
	entries map[string]*sessionLock
}
type sessionLock struct {
	mutex contextMutex
	refs  int
}

func (l *sessionLocks) lock(ctx context.Context, key string) (func(), error) {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*sessionLock)
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &sessionLock{}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()
	drop := func() {
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}
	if err := entry.mutex.LockContext(ctx); err != nil {
		drop()
		return nil, err
	}
	return func() { entry.mutex.Unlock(); drop() }, nil
}
