package file

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const (
	transactionKind    = "caelis.sdk.session.transaction"
	transactionVersion = 1
	transactionSuffix  = ".txn.json"
)

type persistedTransaction struct {
	Kind     string            `json:"kind"`
	Version  int               `json:"version"`
	Document persistedDocument `json:"document"`
	Events   []*session.Event  `json:"events"`

	// Only the writer of this WAL can reuse the exact JSONL records.
	// Recovery decodes the committed batch and proves the missing suffix.
	lines []json.RawMessage
}

// MarshalJSON uses the same event encoding in the WAL and JSONL. Attachment
// references address files published before the WAL commit.
func (record persistedTransaction) MarshalJSON() ([]byte, error) {
	return record.encode()
}

func (record *persistedTransaction) encode() ([]byte, error) {
	lines, err := encodeEventLines(record.Events)
	if err != nil {
		return nil, err
	}
	record.lines = lines
	type transactionJSON persistedTransaction
	return json.Marshal(struct {
		*transactionJSON
		Events []json.RawMessage `json:"events"`
	}{transactionJSON: (*transactionJSON)(record), Events: lines})
}

func transactionPath(documentPath string) string { return documentPath + transactionSuffix }

// commitTransaction commits one document plus any canonical
// events behind a durable WAL. Once the WAL rename succeeds, every later error
// is a committed reporting error: recovery owns completing the document, index,
// and WAL cleanup in that order.
func (s *Store) commitTransaction(
	ctx context.Context,
	record persistedTransaction,
	prewarm *eventAppendPrewarm,
	beforeCommit func() error,
) (result error) {
	if s.writeDocumentFault != nil {
		if err := s.writeDocumentFault(); err != nil {
			return err
		}
	}
	path, err := s.resolveWritePath(record.Document.Session)
	if err != nil {
		return err
	}
	txnPath := transactionPath(path)
	started := time.Now()
	claim, err := s.claimTransactionMarker(ctx)
	s.reportOperation("wal_marker", started, err)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		if releaseErr := s.releaseTransactionMarker(ctx, claim, finished); releaseErr != nil {
			result = committedDocumentWrite(releaseErr)
		}
	}()
	started = time.Now()
	record.Kind = transactionKind
	record.Version = transactionVersion
	record.Document = record.Document.forWrite()
	record.Events = persistedEvents(record.Events)
	data, err := record.encode()
	if err != nil {
		return fmt.Errorf("agent-sdk/session/file: encode transaction: %w", err)
	}
	err = s.replaceDurableFile(ctx, fileOperationReplaceTransaction, txnPath, data, beforeCommit)
	s.reportOperation("wal_commit", started, err)
	if err != nil {
		return err
	}
	started = time.Now()
	err = s.injectTransactionFault("after_commit")
	if err == nil {
		err = s.applyTransaction(ctx, txnPath, record, prewarm.indexFor(path))
	}
	err = committedDocumentWrite(err)
	s.reportOperation("wal_apply", started, err)
	if err != nil {
		return err
	}
	s.cachePath(record.Document.Session.SessionID, path)
	finished = true
	return nil
}

func decodePersistedTransaction(data []byte) (persistedTransaction, error) {
	var raw struct {
		Kind     string            `json:"kind"`
		Version  int               `json:"version"`
		Document json.RawMessage   `json:"document"`
		Events   []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return persistedTransaction{}, err
	}
	if raw.Kind != transactionKind || raw.Version != transactionVersion {
		return persistedTransaction{}, fmt.Errorf("unsupported transaction %q version %d", raw.Kind, raw.Version)
	}
	record := persistedTransaction{Kind: raw.Kind, Version: raw.Version}
	document, err := decodePersistedDocument(raw.Document)
	record.Document = document
	if err != nil {
		return record, err
	}
	record.Events = make([]*session.Event, 0, len(raw.Events))
	seen := make(map[string]bool, len(raw.Events))
	for index, eventRaw := range raw.Events {
		event, err := session.UnmarshalEventJSON(eventRaw)
		if err != nil {
			return record, fmt.Errorf("decode event %d: %w", index, err)
		}
		if event.SessionID != document.Session.SessionID || event.Seq == 0 || strings.TrimSpace(event.ID) == "" || session.IsTransient(event) || seen[event.ID] {
			return record, fmt.Errorf("invalid transaction event identity at index %d", index)
		}
		if index > 0 && event.Seq != record.Events[index-1].Seq+1 {
			return record, fmt.Errorf("non-consecutive transaction event sequence at index %d", index)
		}
		seen[event.ID] = true
		record.Events = append(record.Events, event)
	}
	return record, nil
}

func (s *Store) applyTransaction(
	ctx context.Context,
	path string,
	record persistedTransaction,
	appendIndex *eventAppendIndex,
) error {
	documentPath := strings.TrimSuffix(path, transactionSuffix)
	if len(record.Events) > 0 {
		if err := s.appendMissingTransactionEvents(documentPath, record, appendIndex); err != nil {
			return err
		}
	}
	if err := s.injectTransactionFault("after_event_log"); err != nil {
		return err
	}
	if err := s.writeDocumentAt(ctx, documentPath, record.Document); err != nil {
		return err
	}
	if err := s.injectTransactionFault("after_document"); err != nil {
		return err
	}
	// The SQLite index is derived state, but it is the only lookup/listing
	// path. Keep the committed WAL until the corresponding index entry is
	// durable so a restart can repair an index failure without losing the
	// Session or rebuilding the canonical event log.
	if err := s.upsertSessionIndex(ctx, record.Document.Session, documentPath); err != nil {
		return committedDocumentWrite(err)
	}
	if err := s.injectTransactionFault("after_index"); err != nil {
		return err
	}
	if err := removeFile(ctx, s.diagnostics, fileOperationRemoveTransaction, path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := s.durability.SyncDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return nil
}

func (s *Store) appendMissingTransactionEvents(
	documentPath string,
	batch persistedTransaction,
	appendIndex *eventAppendIndex,
) error {
	events := batch.Events
	if appendIndex == nil {
		// The previous record can be a large tool result. When the locked
		// preparation already decoded that complete prefix, verify its file
		// and tail hash instead of decoding the same payload a second time.
		if len(batch.lines) != 0 {
			cache, err := s.validatedDecodedLog(context.Background(), documentPath)
			if err != nil {
				return err
			}
			if cache != nil && cache.tail.Seq == cache.records.LastSeq && cache.tail.Seq+1 == events[0].Seq {
				return s.appendEventLogLines(documentPath, batch.lines)
			}
		}
		return s.appendMissingTransactionEventsFromTail(documentPath, events)
	}
	// Revalidate the prewarmed snapshot against the locked document, even
	// if another writer replaced or shortened the log before this commit.
	index, err := s.readEventAppendIndexContext(context.Background(), documentPath, appendIndex)
	if err != nil {
		return err
	}
	file, err := os.Open(eventLogPath(documentPath))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if file != nil {
		defer file.Close()
	}
	missing := make([]*session.Event, 0, len(events))
	for _, event := range events {
		id := strings.TrimSpace(event.ID)
		record, exists := index.records.ByID(id)
		if !exists {
			missing = append(missing, event)
			continue
		}
		prior, err := readIndexedEvent(file, record)
		if err != nil {
			return err
		}
		if !sameDurableEvent(prior, event) {
			return &session.EventConflictError{SessionID: event.SessionID, EventID: id}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if len(missing) == len(batch.lines) {
		return s.appendEventLogLines(documentPath, batch.lines)
	}
	return s.appendEventLogTransaction(documentPath, missing)
}

func (s *Store) appendMissingTransactionEventsFromTail(documentPath string, events []*session.Event) error {
	events = persistedEvents(events)
	if len(events) == 0 {
		return nil
	}
	firstSeq := events[0].Seq
	throughSeq, bySeq, err := readEventLogTransactionTail(
		context.Background(), eventLogPath(documentPath), firstSeq,
	)
	if err != nil {
		return err
	}
	missing := make([]*session.Event, 0, len(events))
	for _, event := range events {
		prior := bySeq[event.Seq]
		if prior != nil {
			if !sameDurableEvent(prior, event) {
				return &session.EventConflictError{SessionID: event.SessionID, EventID: event.ID}
			}
			continue
		}
		if event.Seq <= throughSeq {
			return &session.EventConflictError{SessionID: event.SessionID, EventID: event.ID}
		}
		missing = append(missing, event)
	}
	if len(missing) == 0 {
		return nil
	}
	if missing[0].Seq != throughSeq+1 {
		return &session.EventConflictError{SessionID: missing[0].SessionID, EventID: missing[0].ID}
	}
	return s.appendEventLogTransaction(documentPath, missing)
}

// readEventLogTransactionTail reads only the complete suffix that can overlap
// one committed WAL batch. Prepared transaction events have consecutive
// sequence numbers, so recovery can prove presence or absence without
// rebuilding an index over the entire Session history.
func readEventLogTransactionTail(
	ctx context.Context,
	path string,
	firstSeq uint64,
) (uint64, map[uint64]*session.Event, error) {
	var throughSeq uint64
	bySeq := map[uint64]*session.Event{}
	err := walkEventLogTail(ctx, path, func(raw []byte) (bool, error) {
		event, err := decodeEventLogRecord(raw, path, 0)
		if err != nil {
			return false, err
		}
		if throughSeq == 0 {
			throughSeq = event.Seq
		}
		if event.Seq < firstSeq {
			return true, nil
		}
		bySeq[event.Seq] = event
		return event.Seq == firstSeq, nil
	})
	if err != nil {
		return 0, nil, err
	}
	return throughSeq, bySeq, nil
}

func sameDurableEvent(left *session.Event, right *session.Event) bool {
	leftData, leftErr := json.Marshal(session.CloneEvent(left))
	rightData, rightErr := json.Marshal(session.CloneEvent(right))
	return leftErr == nil && rightErr == nil && bytes.Equal(leftData, rightData)
}

func (s *Store) injectTransactionFault(phase string) error {
	if s != nil && s.transactionFault != nil {
		return s.transactionFault(strings.TrimSpace(phase))
	}
	return nil
}
