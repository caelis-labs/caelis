package file

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/appendtx"
)

const (
	maxEventLogCaches     = 8
	maxEventLogCacheBytes = 32 << 20
)

// eventLogCache retains immutable decoded history for a small active-session
// working set. Size accounts retained source bytes and keeps the cache strictly
// bounded. Only the Store extends its append index under the write lock.
type eventLogCache struct {
	info     os.FileInfo
	size     int64
	modTime  time.Time
	offset   int64
	lineNo   int
	tail     eventPageCheckpoint
	events   []*session.Event
	index    appendtx.Index[*session.Event]
	lastUsed uint64
}

func (s *Store) readCachedEventLogContext(ctx context.Context, documentPath string) ([]*session.Event, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Clean(eventLogPath(documentPath))
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.removeEventLogCache(path)
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return s.readCachedEventLog(ctx, file, path, info)
}

func (s *Store) readCachedEventLog(ctx context.Context, file *os.File, path string, info os.FileInfo) ([]*session.Event, error) {
	cache, usable, err := s.usableEventLogCache(ctx, file, path, info)
	if err != nil {
		return nil, err
	}
	if usable && info.Size() == cache.size && info.ModTime().Equal(cache.modTime) {
		s.touchEventLogCache(cache)
		return cache.events, nil
	}

	startOffset := int64(0)
	startLineNo := 0
	lastCheckpoint := eventPageCheckpoint{}
	var prefix []*session.Event
	if usable {
		startOffset = cache.offset
		startLineNo = cache.lineNo
		lastCheckpoint = cache.tail
		prefix = cache.events
	}
	tail, endOffset, endLineNo, lastCheckpoint, err := s.readEventLogTailContext(
		ctx, file, path, startOffset, startLineNo, lastCheckpoint,
	)
	if err != nil {
		return nil, err
	}
	endInfo, err := os.Stat(path)
	if err != nil {
		s.removeEventLogCache(path)
		s.invalidateEventPageIndex(path)
		return nil, err
	}
	if eventPageFileSnapshotChanged(info, endInfo) {
		s.removeEventLogCache(path)
		s.invalidateEventPageIndex(path)
		return nil, fmt.Errorf("agent-sdk/session/file: event log %s changed during cached read", path)
	}

	complete, err := completeEventLogFile(file, endInfo.Size())
	if err != nil {
		return nil, err
	}
	// Readers can still hold the old prefix after releasing the Store lock.
	// Extend past its length without modifying any existing element.
	events := tail
	if usable {
		events = append(prefix, tail...)
	}
	if complete {
		nextCache := &eventLogCache{
			info: info, size: endInfo.Size(), modTime: endInfo.ModTime(),
			offset: endOffset, lineNo: endLineNo, tail: lastCheckpoint, events: events,
		}
		if usable {
			nextCache.index = cache.index
		}
		for _, event := range tail {
			nextCache.index.Add(event, event)
		}
		s.storeEventLogCache(path, nextCache)
	} else {
		s.removeEventLogCache(path)
	}
	return events, nil
}

func (s *Store) usableEventLogCache(
	ctx context.Context,
	file *os.File,
	path string,
	info os.FileInfo,
) (*eventLogCache, bool, error) {
	cache := s.eventLogCaches[path]
	if cache == nil {
		return nil, false, nil
	}
	if cache.info == nil || !os.SameFile(cache.info, info) || info.Size() < cache.size ||
		(info.Size() == cache.size && !info.ModTime().Equal(cache.modTime)) ||
		cache.offset != cache.size || cache.offset > info.Size() {
		s.removeEventLogCache(path)
		return nil, false, nil
	}
	if cache.tail.Seq > 0 {
		valid, err := validateEventPageCheckpoint(ctx, file, info.Size(), cache.tail)
		if err != nil {
			return nil, false, err
		}
		if !valid {
			s.removeEventLogCache(path)
			return nil, false, nil
		}
	}
	return cache, true, nil
}

func (s *Store) readEventLogTailContext(
	ctx context.Context,
	log io.ReadSeeker,
	path string,
	offset int64,
	lineNo int,
	lastCheckpoint eventPageCheckpoint,
) ([]*session.Event, int64, int, eventPageCheckpoint, error) {
	if _, err := log.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, lineNo, lastCheckpoint, err
	}
	reader := bufio.NewReaderSize(log, eventLogReadBufferSize)
	events := make([]*session.Event, 0)
	var overflow []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, offset, lineNo, lastCheckpoint, err
		}
		lineStart := offset
		line, readErr := readEventLogLine(reader, &overflow)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, offset, lineNo, lastCheckpoint, readErr
		}
		offset += int64(len(line))
		lineNo++
		if s.eventLogLineRead != nil {
			s.eventLogLineRead(path, lineNo, lineStart)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) != 0 {
			event, err := decodeEventLogRecord(trimmed, path, lineNo)
			if err != nil {
				return nil, offset, lineNo, lastCheckpoint, err
			}
			events = append(events, session.CloneEvent(event))
			if event.Seq > 0 {
				lastCheckpoint = newEventPageCheckpoint(event.Seq, lineStart, offset, lineNo, line)
			}
		}
	}
	return events, offset, lineNo, lastCheckpoint, nil
}

func completeEventLogFile(file *os.File, size int64) (bool, error) {
	if size == 0 {
		return true, nil
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], size-1); err != nil {
		return false, err
	}
	return last[0] == '\n', nil
}

func (s *Store) storeEventLogCache(path string, cache *eventLogCache) {
	path = filepath.Clean(path)
	if s.eventLogCaches == nil {
		s.eventLogCaches = map[string]*eventLogCache{}
	}
	s.removeEventLogCache(path)
	limit := s.eventLogCacheLimitBytes()
	if cache == nil || cache.size < 0 || cache.size > limit {
		return
	}
	for len(s.eventLogCaches) >= maxEventLogCaches || s.eventLogCacheBytes+cache.size > limit {
		if !s.evictOldestEventLogCache() {
			return
		}
	}
	s.eventLogCacheClock++
	cache.lastUsed = s.eventLogCacheClock
	s.eventLogCaches[path] = cache
	s.eventLogCacheBytes += cache.size
}

func (s *Store) eventLogCacheLimitBytes() int64 {
	if s != nil && s.eventLogCacheMaxBytes > 0 {
		return s.eventLogCacheMaxBytes
	}
	return maxEventLogCacheBytes
}

func (s *Store) touchEventLogCache(cache *eventLogCache) {
	s.eventLogCacheClock++
	cache.lastUsed = s.eventLogCacheClock
}

func (s *Store) removeEventLogCache(path string) {
	path = filepath.Clean(path)
	cache := s.eventLogCaches[path]
	if cache == nil {
		return
	}
	delete(s.eventLogCaches, path)
	s.eventLogCacheBytes -= cache.size
	if s.eventLogCacheBytes < 0 {
		s.eventLogCacheBytes = 0
	}
}

func (s *Store) evictOldestEventLogCache() bool {
	var oldestPath string
	var oldestClock uint64
	for path, cache := range s.eventLogCaches {
		if oldestPath == "" || cache.lastUsed < oldestClock {
			oldestPath = path
			oldestClock = cache.lastUsed
		}
	}
	if oldestPath == "" {
		return false
	}
	s.removeEventLogCache(oldestPath)
	return true
}
