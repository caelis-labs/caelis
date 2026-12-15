package file

import (
	"sort"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// A validated append prefix can also prove which stretches of internal
// records have no canonical or client projection. Record only runs large
// enough to skip an entire read buffer, with consecutive physical records
// and consecutive sequence numbers. Keep the final record for the normal
// page reader to establish its exact NextSeq and checkpoint hash.
type hiddenEventRun struct {
	start, last int64
	through     uint64
	lines       int
}

type hiddenEventRuns struct {
	runs    []hiddenEventRun
	pending hiddenEventRun
	next    int64
}

func (h *hiddenEventRuns) add(e *session.Event, record eventAppendRecord) {
	if e.Seq == 0 || session.IsCanonicalHistoryEvent(e) || session.IsClientReplayEvent(e) {
		h.pending = hiddenEventRun{}
		return
	}
	p := &h.pending
	if p.lines == 0 || h.next != record.offset || p.through+1 != e.Seq {
		*p = hiddenEventRun{start: record.offset}
	}
	p.through, p.last = e.Seq, record.offset
	p.lines++
	h.next = record.offset + int64(record.length)
	if p.last-p.start >= eventLogReadBufferSize {
		h.runs = append(h.runs, *p)
		*p = hiddenEventRun{}
	}
}

func (s *Store) hasHiddenRuns(path string, start eventPageCheckpoint) bool {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	index := s.eventAppendIndexes[path]
	return index != nil && index.hidden.after(start.Offset)
}

func (h hiddenEventRuns) bytes() int64 {
	const bytesPerRun = 32
	return int64(cap(h.runs)) * bytesPerRun
}

func (h hiddenEventRuns) after(offset int64) bool {
	return len(h.runs) > 0 && h.runs[len(h.runs)-1].start >= offset
}

func (h hiddenEventRuns) from(offset int64) []hiddenEventRun {
	first := sort.Search(len(h.runs), func(i int) bool { return h.runs[i].start >= offset })
	return h.runs[first:]
}
