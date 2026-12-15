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

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const (
	maxEventLogCaches     = 8
	maxEventLogCacheBytes = 32 << 20
)

// eventLogCache retains immutable decoded history for a small active-session
// working set. Size accounts retained source bytes and keeps the cache strictly
// bounded. Only the Store extends its append index under the write lock.
type eventLogCache struct {
	eventAppendIndex
	events []*session.Event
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

	if usable {
		// Take exclusive ownership of the maps before extension. If an
		// eviction already handed them to the compact index, this full
		// read must start fresh and never mutate that published prefix.
		s.cacheMu.Lock()
		usable = s.eventLogCaches[path] == cache
		if usable {
			s.removeEventLogCacheLocked(path)
		}
		s.cacheMu.Unlock()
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
	var locations []eventAppendRecord
	tail, endOffset, endLineNo, lastCheckpoint, err := s.readEventLogTailContext(
		ctx, file, path, startOffset, startLineNo, lastCheckpoint, &locations,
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
		nextCache := &eventLogCache{events: events}
		if usable {
			nextCache.eventAppendIndex = cache.eventAppendIndex
		}
		nextCache.info, nextCache.size, nextCache.modTime = info, endInfo.Size(), endInfo.ModTime()
		nextCache.offset, nextCache.lineNo, nextCache.tail = endOffset, endLineNo, lastCheckpoint
		for n, event := range tail {
			record := locations[n]
			record.position = len(prefix) + n
			nextCache.add(event, record)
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
	s.cacheMu.Lock()
	cache := s.eventLogCaches[path]
	s.cacheMu.Unlock()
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
	locations *[]eventAppendRecord,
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
			events = append(events, event)
			if locations != nil {
				*locations = append(*locations, eventAppendRecord{offset: lineStart, length: len(line)})
			}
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
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	path = filepath.Clean(path)
	if s.eventLogCaches == nil {
		s.eventLogCaches = map[string]*eventLogCache{}
	}
	s.removeEventLogCacheLocked(path)
	limit := s.eventLogCacheLimitBytes()
	if cache == nil || cache.size < 0 || cache.size > limit {
		return
	}
	s.eventLogCacheClock++
	cache.lastUsed = s.eventLogCacheClock
	s.removeEventAppendIndexLocked(path)
	s.eventLogCaches[path] = cache
	s.eventLogCacheBytes += cache.size
	s.trimDecodedLocked()
}

func (s *Store) eventLogCacheLimitBytes() int64 {
	if s != nil && s.eventLogCacheMaxBytes > 0 {
		return s.eventLogCacheMaxBytes
	}
	return maxEventLogCacheBytes
}

func (s *Store) touchEventLogCache(cache *eventLogCache) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	s.eventLogCacheClock++
	cache.lastUsed = s.eventLogCacheClock
}

func (s *Store) removeEventLogCache(path string) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.removeEventLogCacheLocked(path)
}

func (s *Store) removeEventLogCacheLocked(path string) {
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

// A budget eviction discards payloads, not a validated index that can
// still fit in the compact cache. Copy the header to detach the event slice.
func (s *Store) demoteEventLogCacheLocked(path string) {
	cache := s.eventLogCaches[path]
	if cache == nil {
		return
	}
	s.removeEventLogCacheLocked(path)
	if cache.info != nil {
		index := cache.eventAppendIndex
		index.accountBytes()
		s.storeEventAppendIndexLocked(path, &index)
	}
}

// Count window payloads against the same decoded byte budget as full
// logs. At most one window can belong to each resident compact index.
// Inspect only sizes and access clocks under cacheMu. Neither eviction
// nor publication reads a file or decodes a record under this lock.
func (s *Store) trimDecodedLocked() {
	for {
		size := s.eventLogCacheBytes
		var cold *eventAppendIndex
		for _, index := range s.eventAppendIndexes {
			if w := index.window; w != nil {
				size += w.size
				if cold == nil || w.lastUsed < cold.window.lastUsed {
					cold = index
				}
			}
		}
		if len(s.eventLogCaches) <= maxEventLogCaches && size <= s.eventLogCacheLimitBytes() {
			return
		}
		var oldestPath string
		var oldestClock uint64
		for path, cache := range s.eventLogCaches {
			if oldestPath == "" || cache.lastUsed < oldestClock {
				oldestPath = path
				oldestClock = cache.lastUsed
			}
		}
		if cold != nil && len(s.eventLogCaches) <= maxEventLogCaches && (oldestPath == "" || cold.window.lastUsed < oldestClock) {
			cold.window = nil
		} else {
			s.demoteEventLogCacheLocked(oldestPath)
		}
	}
}
