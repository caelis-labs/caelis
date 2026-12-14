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
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/storetx"
)

const (
	// Keep small identity indexes for the resident and its Workers even
	// after dropping decoded payloads. The aggregate byte budget applies first.
	maxEventAppendIndexes    = 64
	maxEventAppendIndexBytes = 32 << 20
	eventAppendRecordBytes   = 32
)

// EventReceipt reads an exact durable record using the append index. An
// evicted index can be rebuilt from the durable log without changing Event IDs.
func (s *Store) EventReceipt(ctx context.Context, ref session.SessionRef, id string) (*session.Event, error) {
	var out *session.Event
	err := s.withAdmissionIndex(ctx, ref, func(_ persistedDocument, path string, index *eventAppendIndex, cache []*session.Event) error {
		var err error
		out, err = index.receipt(path, cache, id)
		return err
	})
	return out, err
}

func (index *eventAppendIndex) receipt(path string, cache []*session.Event, id string) (*session.Event, error) {
	record, ok := index.records.ByID(id)
	if !ok {
		return nil, nil
	}
	if cache != nil {
		return session.CloneEvent(cache[record.position]), nil
	}
	f, err := os.Open(eventLogPath(path))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readIndexedEvent(f, record)
}

// AppendMatches observes the same recovery barrier and identity index as
// an append, without allocating IDs or publishing a mutation.
func (s *Store) AppendMatches(ctx context.Context, ref session.SessionRef, events []*session.Event) (revision uint64, matches []*session.Event, err error) {
	err = s.withSessionLock(ctx, ref, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		cut, err := s.eventAppendPreparationContext(ctx, doc, events, nil)
		if err != nil {
			return err
		}
		revision, matches = doc.Session.Revision, session.CloneEvents(cut.existingEvents)
		return nil
	})
	return revision, matches, err
}

// LatestApprovalEvent reads the exact source at the indexed revision while
// holding the same Session lock, without retaining private approval payloads.
func (s *Store) LatestApprovalEvent(ctx context.Context, ref session.SessionRef, id string) (*session.Event, error) {
	var out *session.Event
	err := s.withAdmissionIndex(ctx, ref, func(_ persistedDocument, path string, index *eventAppendIndex, cache []*session.Event) error {
		eventID := index.dispatch.ApprovalEventID(id)
		if eventID == "" {
			return nil
		}
		e, err := index.receipt(path, cache, eventID)
		if err != nil {
			return err
		}
		if e == nil || e.Approval == nil || e.Approval.RequestID != id {
			return fmt.Errorf("%w: indexed approval record does not match", session.ErrUnreadableSession)
		}
		out = e
		return nil
	})
	return out, err
}

// DispatchHistory reads the indexed facts at the same durable cut as receipts.
func (s *Store) DispatchHistory(ctx context.Context, ref session.SessionRef) (session.DispatchHistory, error) {
	var out session.DispatchHistory
	started := time.Now()
	err := s.withAdmissionIndex(ctx, ref, func(_ persistedDocument, _ string, index *eventAppendIndex, _ []*session.Event) error {
		out = index.dispatch.Snapshot()
		return nil
	})
	s.reportOperation("dispatch_history", started, err)
	return out, err
}

// Retain event identities, file locations and admission facts, charging
// the retained projections to the index budget. Other payloads stay on disk.
type eventAppendIndex struct {
	info     os.FileInfo
	size     int64
	modTime  time.Time
	offset   int64
	lineNo   int
	tail     eventPageCheckpoint
	records  storetx.Index[eventAppendRecord]
	dispatch session.DispatchIndex
	turn     turnIndex
	hidden   hiddenEventRuns
	window   *invocationCache // guarded by cacheMu, never part of the identity index budget
	bytes    int64
	lastUsed uint64
}

type eventAppendRecord struct {
	offset   int64
	length   int
	position int // decoded-cache position, ignored for disk reads
}

func (index *eventAppendIndex) add(e *session.Event, record eventAppendRecord) {
	index.records.Add(e, record)
	index.turn.add(e, record)
	index.dispatch.Append(e)
	index.hidden.add(e, record)
}

func (index *eventAppendIndex) accountBytes() {
	index.bytes = index.records.Bytes(eventAppendRecordBytes) + index.dispatch.Bytes() + index.turn.bytes() + index.hidden.bytes()
}

type eventAppendPreparation struct {
	existingEvents []*session.Event
	allocate       session.EventIDAllocator
	lastSeq        uint64
}

// A single append can target only one document. A speculative path must
// match the path resolved under the Store lock before its index is reused.
type eventAppendPrewarm struct {
	path  string
	index *eventAppendIndex
}

func (p *eventAppendPrewarm) indexFor(documentPath string) *eventAppendIndex {
	if p == nil || p.path != filepath.Clean(documentPath) {
		return nil
	}
	return p.index
}

func (s *Store) decodedLog(documentPath string) *eventLogCache {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.eventLogCaches[filepath.Clean(eventLogPath(documentPath))]
}

// Never construct a second index for a warm model history. Revalidate its
// physical identity and catch up peer appends under the Session lock first.
func (s *Store) validatedDecodedLog(ctx context.Context, path string) (*eventLogCache, error) {
	if s.decodedLog(path) == nil {
		return nil, nil
	}
	// A peer or the append path can grow the log beyond the decoded
	// budget. Do not decode a tail only to immediately evict the result.
	logPath := filepath.Clean(eventLogPath(path))
	if info, err := os.Stat(logPath); err == nil && info.Size() > s.eventLogCacheLimitBytes() {
		// The locked index lookup will take the validated prefix.
		return nil, nil
	}
	if _, err := s.readCachedEventLogContext(ctx, path); err != nil {
		return nil, err
	}
	return s.decodedLog(path), nil
}

// Extend an already warm decoded log. A large cold append should not evict
// every other Session's working set just to look up an event identity.
func (s *Store) preferDecodedAppend(path string, size int64) bool {
	if size > s.eventLogCacheLimitBytes() {
		return false
	}
	key := filepath.Clean(eventLogPath(path))
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	const share = maxEventLogCacheBytes / maxEventLogCaches
	if cached := s.eventLogCaches[key]; cached != nil {
		return size-cached.size <= share
	}
	return size <= share && s.eventAppendIndexes[key] == nil
}

func (s *Store) prewarmEventAppendIndexContext(
	ctx context.Context,
	ref session.SessionRef,
) (*eventAppendPrewarm, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref = session.NormalizeSessionRef(ref)
	if ref.SessionID == "" {
		return nil, nil
	}
	// Use the indexed path when known. On a cold Store the filename is
	// speculative. The transaction checks the authoritative address again.
	documentPath := s.cachedPath(ref.SessionID)
	if documentPath == "" {
		documentPath, _ = s.findDocumentPath(ref.SessionID, ref.WorkspaceKey)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(documentPath) != "" {
		info, err := os.Stat(eventLogPath(documentPath))
		switch {
		case err == nil && !s.preferDecodedAppend(documentPath, info.Size()):
			index, err := s.prewarmIndex(ctx, documentPath)
			// A speculative filename match can belong to another opaque ID.
			// The locked lookup reports content errors from the exact Session.
			if errors.Is(err, session.ErrUnreadableSession) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return &eventAppendPrewarm{path: documentPath, index: index}, nil
		case os.IsNotExist(err):
			return nil, nil
		case err != nil:
			return nil, err
		}
	}
	return nil, nil
}

func (s *Store) eventAppendPreparationContext(
	ctx context.Context,
	doc persistedDocument,
	incoming []*session.Event,
	prewarm *eventAppendPrewarm,
) (eventAppendPreparation, error) {
	documentPath, err := s.resolveWritePath(doc.Session)
	if err != nil {
		return eventAppendPreparation{}, err
	}
	logInfo, statErr := os.Stat(eventLogPath(documentPath))
	if statErr == nil && s.preferDecodedAppend(documentPath, logInfo.Size()) {
		if _, err := s.readCachedEventLogContext(ctx, documentPath); err != nil {
			return eventAppendPreparation{}, err
		}
		if cache := s.decodedLog(documentPath); cache != nil {
			var existing []*session.Event
			for _, record := range cache.records.Matches(incoming) {
				existing = append(existing, cache.events[record.position])
			}
			return eventAppendPreparation{
				existingEvents: existing,
				allocate:       cache.records.Allocator(s.eventIDGenerator),
				lastSeq:        cache.records.LastSeq,
			}, nil
		}
	}
	if statErr != nil && !os.IsNotExist(statErr) {
		return eventAppendPreparation{}, statErr
	}
	seed := prewarm.indexFor(documentPath)
	index, err := s.readEventAppendIndexContext(ctx, documentPath, seed)
	if err != nil {
		return eventAppendPreparation{}, err
	}
	if prewarm != nil {
		prewarm.path, prewarm.index = filepath.Clean(documentPath), index
	}
	records := index.records.Matches(incoming)
	existingEvents := make([]*session.Event, 0, len(records))
	if len(records) > 0 {
		file, err := os.Open(eventLogPath(documentPath))
		if err != nil {
			return eventAppendPreparation{}, err
		}
		defer file.Close()
		for _, record := range records {
			event, err := readIndexedEvent(file, record)
			if err != nil {
				return eventAppendPreparation{}, err
			}
			existingEvents = append(existingEvents, event)
		}
	}
	return eventAppendPreparation{
		existingEvents: existingEvents,
		allocate:       index.records.Allocator(s.eventIDGenerator),
		lastSeq:        index.records.LastSeq,
	}, nil
}

// Speculative callers may carry a pointer through eviction, but never
// inspect its contents. Only the locked Session owner may extend a published
// index. Revalidate the file and anchor at the actual point of use.
func (s *Store) prewarmIndex(ctx context.Context, documentPath string) (*eventAppendIndex, error) {
	unlock, err := s.eventAppendIndexMu.lock(ctx, documentPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.cacheMu.Lock()
	path := filepath.Clean(eventLogPath(documentPath))
	index, decoded := s.eventAppendIndexes[path], s.eventLogCaches[path]
	s.cacheMu.Unlock()
	if decoded != nil {
		return nil, nil
	}
	if index != nil {
		return index, nil
	}
	return s.readEventAppendIndexLocked(ctx, documentPath, nil)
}

func (s *Store) readEventAppendIndexContext(
	ctx context.Context,
	documentPath string,
	seed *eventAppendIndex,
) (*eventAppendIndex, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unlock, err := s.eventAppendIndexMu.lock(ctx, documentPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if seed == nil {
		// The decoded budget limits payload retention, not continuity of
		// the identity, binding or checkpoint indexes. Transfer only the
		// index and revalidate its physical anchor before extending it.
		path := filepath.Clean(eventLogPath(documentPath))
		s.cacheMu.Lock()
		if cache := s.eventLogCaches[path]; cache != nil {
			s.removeEventLogCacheLocked(path)
			index := cache.eventAppendIndex
			index.accountBytes()
			seed = &index
		}
		s.cacheMu.Unlock()
	}
	return s.readEventAppendIndexLocked(ctx, documentPath, seed)
}

func (s *Store) readEventAppendIndexLocked(
	ctx context.Context,
	documentPath string,
	seed *eventAppendIndex,
) (*eventAppendIndex, error) {
	path := filepath.Clean(eventLogPath(documentPath))
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.removeEventAppendIndex(path)
			return &eventAppendIndex{}, nil
		}
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	index, usable, err := s.usableEventAppendIndex(ctx, file, path, info, seed)
	if err != nil {
		return nil, err
	}
	if usable && info.Size() == index.size && info.ModTime().Equal(index.modTime) {
		s.cacheMu.Lock()
		defer s.cacheMu.Unlock()
		if s.eventAppendIndexes[path] == index {
			s.touchEventAppendIndex(index)
		} else {
			s.storeEventAppendIndexLocked(path, index)
		}
		return index, nil
	}
	if !usable {
		index = &eventAppendIndex{}
	} else {
		// Unpublish before extending in place. A prewarm that survived
		// eviction is usable again only after successful tail validation.
		// A failed catch-up must also invalidate those outstanding pointers.
		s.removeEventAppendIndex(path)
		index.info = nil
	}
	if _, err := file.Seek(index.offset, io.SeekStart); err != nil {
		s.removeEventAppendIndex(path)
		return nil, err
	}

	snapshotSize := info.Size()
	reader := bufio.NewReaderSize(io.LimitReader(file, snapshotSize-index.offset), eventLogReadBufferSize)
	var overflow []byte
	for {
		if err := ctx.Err(); err != nil {
			s.removeEventAppendIndex(path)
			return nil, err
		}
		lineStart := index.offset
		line, readErr := readEventLogLine(reader, &overflow)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if errors.Is(readErr, io.EOF) && !bytes.HasSuffix(line, []byte("\n")) {
			// The snapshot may catch an in-flight or crash-truncated append. Retain
			// only its complete prefix; the locked catch-up will observe the final
			// record or the append path will truncate it.
			break
		}
		nextOffset := index.offset + int64(len(line))
		nextLineNo := index.lineNo + 1
		if s.eventLogLineRead != nil {
			s.eventLogLineRead(path, nextLineNo, lineStart)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			s.removeEventAppendIndex(path)
			return nil, readErr
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) != 0 {
			event, err := decodeEventLogRecord(trimmed, path, nextLineNo)
			if err != nil {
				s.removeEventAppendIndex(path)
				return nil, err
			}
			record := eventAppendRecord{offset: lineStart, length: len(line)}
			index.add(event, record)
			if event.Seq > 0 {
				index.tail = newEventPageCheckpoint(event.Seq, lineStart, nextOffset, nextLineNo, line)
			}
		}
		index.offset = nextOffset
		index.lineNo = nextLineNo
		if errors.Is(readErr, io.EOF) {
			break
		}
	}

	endInfo, err := os.Stat(path)
	if err != nil {
		s.removeEventAppendIndex(path)
		return nil, err
	}
	if !os.SameFile(info, endInfo) || endInfo.Size() < index.offset {
		s.removeEventAppendIndex(path)
		return nil, fmt.Errorf("agent-sdk/session/file: event log %s changed during append index read", path)
	}
	if index.tail.Seq > 0 {
		valid, err := validateEventPageCheckpoint(ctx, file, endInfo.Size(), index.tail)
		if err != nil {
			return nil, err
		}
		if !valid {
			s.removeEventAppendIndex(path)
			return nil, fmt.Errorf("agent-sdk/session/file: event log %s prefix changed during append index read", path)
		}
	}
	if index.offset == 0 && snapshotSize > 0 {
		s.removeEventAppendIndex(path)
		return index, nil
	}
	s.publishAppendIndex(path, index, info)
	return index, nil
}

func (s *Store) publishAppendIndex(path string, index *eventAppendIndex, info os.FileInfo) {
	index.accountBytes()
	index.info = info
	index.size = index.offset
	index.modTime = info.ModTime()
	s.storeEventAppendIndex(path, index)
}

// The caller owns both the Session and the speculative index lock. Finite
// reads can reuse a validated prefix but never extend it. Never splice a
// page across a gap or publish a partial update after a failed read.
func (s *Store) replayAppendIndex(ctx context.Context, file *os.File, path string, info os.FileInfo, start eventPageCheckpoint, extend bool) (*eventAppendIndex, []hiddenEventRun) {
	s.cacheMu.Lock()
	if extend {
		s.demoteEventLogCacheLocked(path)
	}
	seed := s.eventAppendIndexes[path]
	s.cacheMu.Unlock()
	if seed != nil && (seed.offset < start.Offset || (seed.offset >= info.Size() && !seed.hidden.after(start.Offset))) {
		return nil, nil
	}
	index, usable, err := s.usableEventAppendIndex(ctx, file, path, info, seed)
	if err != nil {
		return nil, nil
	}
	if !usable {
		if !extend || start.Offset != 0 {
			return nil, nil
		}
		return &eventAppendIndex{}, nil
	}
	runs := index.hidden.from(start.Offset)
	if !extend || index.offset >= info.Size() {
		return nil, runs
	}
	s.removeEventAppendIndex(path)
	index.info = nil
	return index, runs
}

func (s *Store) usableEventAppendIndex(
	ctx context.Context,
	file *os.File,
	path string,
	info os.FileInfo,
	seed *eventAppendIndex,
) (*eventAppendIndex, bool, error) {
	index := seed
	if index == nil {
		s.cacheMu.Lock()
		index = s.eventAppendIndexes[path]
		s.cacheMu.Unlock()
	}
	if index == nil {
		return nil, false, nil
	}
	// A replay page can stop before EOF. Detect replacement or truncation
	// against the physical snapshot, even when the indexed prefix is shorter.
	if index.info == nil || !os.SameFile(index.info, info) || info.Size() < index.info.Size() ||
		(info.Size() == index.info.Size() && !info.ModTime().Equal(index.modTime)) ||
		index.offset != index.size || index.offset > info.Size() {
		s.removeEventAppendIndex(path)
		return nil, false, nil
	}
	if index.tail.Seq > 0 {
		valid, err := validateEventPageCheckpoint(ctx, file, info.Size(), index.tail)
		if err != nil {
			return nil, false, err
		}
		if !valid {
			s.removeEventAppendIndex(path)
			return nil, false, nil
		}
	}
	return index, true, nil
}

func (s *Store) storeEventAppendIndex(path string, index *eventAppendIndex) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.storeEventAppendIndexLocked(path, index)
}

func (s *Store) storeEventAppendIndexLocked(path string, index *eventAppendIndex) {
	path = filepath.Clean(path)
	if s.eventAppendIndexes == nil {
		s.eventAppendIndexes = map[string]*eventAppendIndex{}
	}
	s.removeEventAppendIndexLocked(path)
	if index == nil || index.bytes < 0 || index.bytes > maxEventAppendIndexBytes {
		return
	}
	for len(s.eventAppendIndexes) >= maxEventAppendIndexes || s.eventAppendIndexBytes+index.bytes > maxEventAppendIndexBytes {
		if !s.evictOldestEventAppendIndex() {
			return
		}
	}
	s.eventAppendIndexClock++
	index.lastUsed = s.eventAppendIndexClock
	s.eventAppendIndexes[path] = index
	s.eventAppendIndexBytes += index.bytes
	// A detached index may have come back after other Sessions filled the
	// decoded budget. Reconcile its immutable payloads on publication.
	if index.window != nil {
		s.trimDecodedLocked()
	}
}

func (s *Store) touchEventAppendIndex(index *eventAppendIndex) {
	s.eventAppendIndexClock++
	index.lastUsed = s.eventAppendIndexClock
}

func (s *Store) removeEventAppendIndex(path string) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.removeEventAppendIndexLocked(path)
}
func (s *Store) removeEventAppendIndexLocked(path string) {
	path = filepath.Clean(path)
	index := s.eventAppendIndexes[path]
	if index == nil {
		return
	}
	delete(s.eventAppendIndexes, path)
	s.eventAppendIndexBytes -= index.bytes
	if s.eventAppendIndexBytes < 0 {
		s.eventAppendIndexBytes = 0
	}
}

func (s *Store) evictOldestEventAppendIndex() bool {
	var oldestPath string
	var oldestClock uint64
	for path, index := range s.eventAppendIndexes {
		if oldestPath == "" || index.lastUsed < oldestClock {
			oldestPath = path
			oldestClock = index.lastUsed
		}
	}
	if oldestPath == "" {
		return false
	}
	s.removeEventAppendIndexLocked(oldestPath)
	return true
}

func readIndexedEvent(file *os.File, record eventAppendRecord) (*session.Event, error) {
	if file == nil || record.offset < 0 || record.length <= 0 {
		return nil, fmt.Errorf("agent-sdk/session/file: invalid event append index record")
	}
	data := make([]byte, record.length)
	n, err := file.ReadAt(data, record.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n != len(data) {
		return nil, io.ErrUnexpectedEOF
	}
	event, err := decodeEventLogRecord(bytes.TrimSpace(data), file.Name(), 0)
	if err != nil {
		return nil, err
	}
	return session.CloneEvent(event), nil
}
