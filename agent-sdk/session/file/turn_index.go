package file

import (
	"context"
	"os"
	"sort"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/session/internal/storetx"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// turnIndex belongs to a validated immutable log prefix. It does not decide
// what a model sees. Keep the checkpoint and its entire uncovered source,
// including records written before the checkpoint itself.
type turnIndex struct {
	source   []sourceLocation
	coverage uint64
	retained []sourceLocation
	prefix   session.InvocationPrefix
	full     bool
	tools    settledTools
}

type sourceLocation struct {
	seq    uint64
	id     string
	record eventAppendRecord
}

func (i *turnIndex) add(event *session.Event, record eventAppendRecord) {
	i.tools.add(event, record.length)
	if !session.IsMainInvocationVisibleEvent(event) {
		return
	}
	if event.Seq == 0 || len(i.source) > 0 && i.source[len(i.source)-1].seq >= event.Seq {
		i.full = true
	}
	if !i.full {
		var err error
		i.prefix, err = i.prefix.WithEvent(session.CanonicalizeEvent(event))
		if err != nil {
			i.full = true
		}
	}
	i.source = append(i.source, sourceLocation{seq: event.Seq, id: event.ID, record: record})
	data, ok := session.CheckpointDataFromEvent(event)
	if !ok || !data.CoversPrefix() || data.SummarizedThroughSeq >= event.Seq || data.SummarizedThroughSeq < i.coverage {
		return
	}
	i.coverage = data.SummarizedThroughSeq
	i.retained = nil
	if len(data.RetainedInputIDs) == 0 {
		return
	}
	// Resolve retained locations once when the cut advances, preserving
	// source order even when the checkpoint lists them in another order.
	ids := make(map[string]bool, len(data.RetainedInputIDs))
	for _, id := range data.RetainedInputIDs {
		ids[id] = true
	}
	for _, item := range i.source {
		if item.seq <= i.coverage && ids[item.id] {
			i.retained = append(i.retained, item)
		}
	}
}

func (i turnIndex) locations() []sourceLocation {
	if i.coverage == 0 || i.full {
		return i.source
	}
	start := sort.Search(len(i.source), func(n int) bool { return i.source[n].seq > i.coverage })
	if len(i.retained) == 0 {
		return i.source[start:]
	}
	return append(i.retained[:len(i.retained):len(i.retained)], i.source[start:]...)
}

// settledTools is only a proof that no repair is needed. Validate each run
// of adjacent calls using the canonical batch rules. Ambiguity, legacy
// messages, unexpected results and unresolved calls require full pairing.
type settledTools struct {
	calls      map[tool.InvocationContext]callIdentity
	batch      []*session.Event
	batchBytes int64
	open       int
	uncertain  bool
}
type callIdentity struct{ id, name string }

func (p *settledTools) add(e *session.Event, size int) {
	if p.uncertain {
		return
	}
	switch e.Type {
	case session.EventTypeToolCall:
		if e.Tool == nil || e.Tool.Execution.ItemID == "" || len(p.batch) >= 256 {
			*p = settledTools{uncertain: true}
			return
		}
		p.batch = append(p.batch, e)
		p.batchBytes += int64(size)
		return
	case session.EventTypeAssistant:
		if e.Message != nil && e.Message.ToolCallCount() != 0 {
			*p = settledTools{uncertain: true}
			return
		}
	}
	if len(p.batch) > 0 {
		pairs, err := session.PairToolFacts(p.batch)
		p.batch = nil
		p.batchBytes = 0
		if err != nil {
			*p = settledTools{uncertain: true}
			return
		}
		if p.calls == nil {
			p.calls = make(map[tool.InvocationContext]callIdentity)
		}
		for _, pair := range pairs {
			t := pair.Call.Tool
			if _, seen := p.calls[t.Execution]; seen || t.ID == "" || t.Name == "" {
				*p = settledTools{uncertain: true}
				return
			}
			p.calls[t.Execution] = callIdentity{t.ID, t.Name}
			p.open++
		}
	}
	if e.Type != session.EventTypeToolResult {
		return
	}
	t := e.Tool
	if t == nil || t.ID == "" || t.Execution.ItemID == "" || p.calls[t.Execution] != (callIdentity{t.ID, t.Name}) {
		*p = settledTools{uncertain: true}
		return
	}
	p.calls[t.Execution] = callIdentity{} // reject a second outcome or reused execution
	p.open--
}

func (p settledTools) complete() bool { return !p.uncertain && p.open == 0 && len(p.batch) == 0 }

func (i turnIndex) bytes() int64 {
	return int64(cap(i.source)+cap(i.retained))*56 + int64(len(i.tools.calls))*96 + i.tools.batchBytes + 160
}

func (s *Store) withAdmissionIndex(ctx context.Context, ref session.SessionRef, read func(persistedDocument, string, *eventAppendIndex, []*session.Event) error) error {
	return s.withSessionLock(ctx, ref, func() error {
		doc, err := s.readDocumentForRef(ref)
		if err != nil {
			return err
		}
		path, err := s.resolveWritePath(doc.Session)
		if err != nil {
			return err
		}
		cache, err := s.validatedDecodedLog(ctx, path)
		if err != nil {
			return err
		}
		if cache != nil {
			return read(doc, path, &cache.eventAppendIndex, cache.events)
		}
		index, err := s.readEventAppendIndexContext(ctx, path, nil)
		if err != nil {
			return err
		}
		return read(doc, path, index, nil)
	})
}

// PendingToolCalls skips a fully settled prefix. All other cuts use the
// authoritative repair projection, including the revision read with it.
func (s *Store) PendingToolCalls(ctx context.Context, ref session.SessionRef) (revision uint64, calls []*session.Event, err error) {
	started := time.Now()
	defer func() { s.reportOperation("pending_calls", started, err) }()
	var complete bool
	err = s.withAdmissionIndex(ctx, ref, func(doc persistedDocument, _ string, index *eventAppendIndex, _ []*session.Event) error {
		complete = index.turn.tools.complete()
		revision = doc.Session.Revision
		return nil
	})
	if err != nil || complete {
		return revision, nil, err
	}
	doc, events, err := s.readEventHistory(ctx, ref)
	if err != nil {
		return 0, nil, err
	}
	calls, err = session.PendingToolCalls(events)
	return doc.Session.Revision, calls, err
}

// LoadInvocationSession returns a checkpoint-relative source only for model
// assembly. Full history, provenance and replay still use LoadSession.
func (s *Store) LoadInvocationSession(ctx context.Context, ref session.SessionRef) (session.InvocationWindow, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	var loaded session.InvocationWindow
	err := s.withAdmissionIndex(ctx, ref, func(doc persistedDocument, path string, index *eventAppendIndex, cache []*session.Event) error {
		loaded.Session = session.CloneSession(doc.Session)
		loaded.State = storetx.MutableState(doc.State)
		locations := index.turn.locations()
		if len(locations) < len(index.turn.source) {
			prefix := index.turn.prefix
			loaded.Prefix = &prefix
		}
		if len(locations) == 0 {
			return nil
		}
		var f *os.File
		if cache == nil {
			var err error
			f, err = os.Open(eventLogPath(path))
			if err != nil {
				return err
			}
			defer f.Close()
		}
		loaded.Events = make([]*session.Event, 0, len(locations))
		for _, item := range locations {
			if err := ctx.Err(); err != nil {
				return err
			}
			var e *session.Event
			if cache != nil {
				e = cache[item.record.position]
			} else {
				var err error
				e, err = readIndexedEvent(f, item.record)
				if err != nil {
					return err
				}
			}
			loaded.Events = append(loaded.Events, session.CanonicalizeEvent(e))
		}
		return nil
	})
	s.reportOperation("invocation_history", started, err)
	if err != nil {
		return session.InvocationWindow{}, err
	}
	return loaded, nil
}
