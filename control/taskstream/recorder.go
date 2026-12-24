package taskstream

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/history"
	"github.com/caelis-labs/caelis/control/streamspool"
)

const (
	taskOutputRecordType     uint16 = 1
	taskOutputReleaseTimeout        = 5 * time.Second
	taskOutputFlushInterval         = 40 * time.Millisecond
	taskOutputBatchBytes            = 64 << 10
	taskOutputQueueBytes            = 32 << 20
	taskOutputGlobalBytes           = 64 << 20
	taskOutputQueueRecords          = 8192
)

type recordedTaskOutput struct {
	TerminalID string              `json:"terminal_id,omitempty"`
	ActivityID string              `json:"activity_id,omitempty"`
	Event      taskapi.OutputEvent `json:"event"`
}

// Recorder binds trusted Task identity to raw SDK output and appends it to the
// Control-owned transient spool. It owns no Task lifecycle authority.
type Recorder struct {
	snapshots   *childSnapshots
	compactMu   sync.Mutex // bounds concurrent projection memory across Tasks
	store       streamspool.Store
	diagnostics *slog.Logger

	mu          sync.Mutex
	writers     map[streamspool.LogicalKey]*recordingPartition
	followers   map[taskapi.Ref]int
	queuedBytes atomic.Int64
	closed      bool
}

type recordingPartition struct {
	// historyOnly is protected by Recorder.mu. A live binding takes ownership.
	historyOnly       bool
	followLease       bool
	discardSnapshot   atomic.Bool
	preview           commandPreview
	subagent          bool
	writtenBytes      int
	lastTurn          string
	turnCount         int
	writer            streamspool.Writer // worker-owned after registration
	sessionID, taskID string
	mu                sync.Mutex // never held during store or file I/O
	queue             []outputWrite
	bytes, records    int
	failure           error
	released          bool
	wake              chan struct{}
	done              chan struct{}
}

type outputWrite struct {
	partial bool
	stream  func(streamspool.LogicalKey) error
	records []streamspool.Record
	bytes   int
	replace bool
	seal    bool
	barrier chan error
}

type boundRecorder struct {
	recorder          *Recorder
	partition         *recordingPartition
	binding           taskapi.OutputBinding
	partitionTerminal bool
	ownsHistory       bool
}

// NewRecorder creates one process-local Task recorder. A nil Store produces
// no-op observers so authoritative Task results remain available.
func NewRecorder(store streamspool.Store, diagnostics *slog.Logger) *Recorder {
	return &Recorder{store: store, diagnostics: diagnostics, writers: map[streamspool.LogicalKey]*recordingPartition{}}
}

// BindTaskOutput installs or reuses the single writer for a stable Task. A
// later child activity shares the partition and receives only a new binding.
func (r *Recorder) BindTaskOutput(ctx context.Context, binding taskapi.OutputBinding) taskapi.OutputObserver {
	return r.bindOutput(ctx, binding, false)
}

func (r *Recorder) bindOutput(ctx context.Context, binding taskapi.OutputBinding, history bool) taskapi.OutputObserver {
	binding.SessionID = strings.TrimSpace(binding.SessionID)
	binding.TaskID = strings.TrimSpace(binding.TaskID)
	binding.TerminalID = strings.TrimSpace(binding.TerminalID)
	binding.ActivityID = strings.TrimSpace(binding.ActivityID)
	if r == nil || r.store == nil || binding.SessionID == "" || binding.TaskID == "" {
		return taskapi.NopOutputObserver()
	}
	logical := streamspool.LogicalKey{
		Namespace: streamspool.NamespaceTask,
		Digest:    streamspool.DigestStrings(binding.SessionID, binding.TaskID),
	}
	r.mu.Lock()
	partition := r.writers[logical]
	unpublished := history
	if r.closed {
		r.mu.Unlock()
		return taskapi.NopOutputObserver()
	}
	if partition != nil {
		partition.mu.Lock()
		failed := partition.failure != nil
		partition.mu.Unlock()
		if failed {
			select {
			case <-partition.done:
				// A new binding may recover a failed cache through ordered
				// provider replay. Old observers remain failed, never redirected.
				partition = nil
				unpublished = true
			default:
			}
		}
	}
	ownsHistory := history && partition == nil
	if partition == nil {
		writer, err := r.store.Register(ctx, logical, streamspool.WriterOptions{OriginComplete: binding.StartsAtTaskOrigin, Unpublished: unpublished})
		if errors.Is(err, streamspool.ErrInUse) && binding.Kind == taskapi.KindSubagent {
			// A retired connection can leave a sealed incarnation behind. Its
			// replacement stays private until session/load supplies the origin.
			writer, err = r.store.Register(ctx, logical, streamspool.WriterOptions{Unpublished: true})
		}
		if err != nil {
			r.mu.Unlock()
			r.logFailure("register", binding, err)
			return taskapi.NopOutputObserver()
		}
		partition = &recordingPartition{historyOnly: history, writer: writer, subagent: binding.Kind == taskapi.KindSubagent, sessionID: binding.SessionID, taskID: binding.TaskID, wake: make(chan struct{}, 1), done: make(chan struct{})}
		r.writers[logical] = partition
		go r.writeLoop(logical, partition)
	} else if !history {
		partition.historyOnly = false
	}
	r.mu.Unlock()
	return &boundRecorder{
		recorder: r, partition: partition, binding: binding, ownsHistory: ownsHistory,
		partitionTerminal: binding.Kind == taskapi.KindCommand || binding.Kind == taskapi.KindCodeMode,
	}
}

// ObserveTaskOutput copies and admits an event into bounded memory. Consumer
// speed and window compaction are never on this callback's lock path.
func (o *boundRecorder) ObserveTaskOutput(ctx context.Context, event taskapi.OutputEvent) error {
	if o == nil || o.partition == nil {
		return nil
	}
	if event.ProducerClosed && !event.Closed {
		return o.recorder.enqueue(o.partition, outputWrite{seal: true})
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now()
	}
	o.partition.mu.Lock()
	if o.binding.Kind == taskapi.KindCommand && !o.partition.released && o.partition.failure == nil {
		o.partition.preview.observe(o.binding.TerminalID, event)
	}
	payload, err := json.Marshal(recordedTaskOutput{TerminalID: o.binding.TerminalID, ActivityID: o.binding.ActivityID, Event: cloneOutputEvent(event)})
	if err != nil {
		o.partition.mu.Unlock()
		return o.recorder.failQueue(o.partition, err)
	}
	if len(payload) > history.TranscriptBytes/2 {
		// This is a disposable presentation record. A huge tool result must
		// not poison the writer and hide every subsequent approval or final.
		event.Event = &session.Event{Type: session.EventTypeNotice, Time: event.OccurredAt,
			Notice: &session.EventNotice{Level: "info", Text: "Large event omitted from display"}}
		event.Text = ""
		payload, err = json.Marshal(recordedTaskOutput{TerminalID: o.binding.TerminalID, ActivityID: o.binding.ActivityID, Event: event})
		if err != nil {
			o.partition.mu.Unlock()
			return o.recorder.failQueue(o.partition, err)
		}
	}
	return o.recorder.enqueueLocked(o.partition, outputWrite{
		records: []streamspool.Record{{Type: taskOutputRecordType, OccurredAt: event.OccurredAt, Payload: payload}}, bytes: len(payload),
		seal: event.ProducerClosed || event.Closed && o.partitionTerminal,
	})
}

// ReplaceTaskHistory queues an atomic cache replacement ahead of subsequent
// live events. Only the writer publishes it, after every replay record is written.
func (o *boundRecorder) ReplaceTaskHistory(ctx context.Context, events []*session.Event) error {
	if o == nil || o.partition == nil {
		return nil
	}
	var window history.Transcript
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		window.Append(event)
	}
	item := outputWrite{replace: true, partial: window.Trimmed()}
	for _, event := range window.Events() {
		record, err := historyOutputRecord(o.binding.ActivityID, event)
		if err != nil {
			return err
		}
		item.records = append(item.records, record)
		item.bytes += len(record.Payload)
	}
	return o.recorder.enqueue(o.partition, item)
}

func (r *Recorder) enqueue(p *recordingPartition, item outputWrite) error {
	p.mu.Lock()
	return r.enqueueLocked(p, item)
}

// enqueueLocked always unlocks p.mu; neither it nor a producer waits for I/O.
func (r *Recorder) enqueueLocked(p *recordingPartition, item outputWrite) error {
	defer p.mu.Unlock()
	if p.failure != nil {
		return p.failure
	}
	if p.released {
		return streamspool.ErrClosed
	}
	if len(p.queue) >= taskOutputQueueRecords || p.records+len(item.records) > taskOutputQueueRecords || p.bytes+item.bytes > taskOutputQueueBytes {
		p.failure = streamspool.ErrLimit
		signalOutputWriter(p)
		return p.failure
	}
	if total := r.queuedBytes.Add(int64(item.bytes)); total > taskOutputGlobalBytes {
		r.queuedBytes.Add(-int64(item.bytes))
		p.failure = streamspool.ErrLimit
		signalOutputWriter(p)
		return p.failure
	}
	p.bytes += item.bytes
	p.records += len(item.records)
	p.queue = append(p.queue, item)
	if item.seal {
		p.released = true
	}
	signalOutputWriter(p)
	return nil
}

func signalOutputWriter(p *recordingPartition) {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (r *Recorder) failQueue(p *recordingPartition, err error) error {
	p.mu.Lock()
	if p.failure == nil {
		p.failure = err
	}
	signalOutputWriter(p)
	p.mu.Unlock()
	return err
}

// Flush waits for observations already accepted by a Task writer. It is a
// reader/lifecycle barrier, never called by live producer callbacks.
func (r *Recorder) Flush(ctx context.Context, ref taskapi.Ref) error {
	if r == nil {
		return nil
	}
	logical := streamspool.LogicalKey{Namespace: streamspool.NamespaceTask, Digest: streamspool.DigestStrings(ref.SessionID, ref.TaskID)}
	r.mu.Lock()
	p := r.writers[logical]
	r.mu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	released := p.released
	failure := p.failure
	p.mu.Unlock()
	if failure != nil {
		return failure
	}
	if released {
		return waitOutputDone(ctx, p)
	}
	barrier := make(chan error, 1)
	if err := r.enqueue(p, outputWrite{barrier: barrier}); err != nil {
		if errors.Is(err, streamspool.ErrClosed) {
			return waitOutputDone(ctx, p)
		}
		return err
	}
	select {
	case err := <-barrier:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitOutputDone(ctx context.Context, p *recordingPartition) error {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.failure
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReleaseTask permanently closes one Task partition after its product address
// is released. It is a Control lifecycle API; producer-facing SDK interfaces
// remain limited to binding and pushing raw output.
func (r *Recorder) ReleaseTask(ctx context.Context, ref taskapi.Ref) error {
	if r == nil {
		return nil
	}
	ref.SessionID = strings.TrimSpace(ref.SessionID)
	ref.TaskID = strings.TrimSpace(ref.TaskID)
	if ref.SessionID == "" || ref.TaskID == "" {
		return nil
	}
	logical := streamspool.LogicalKey{
		Namespace: streamspool.NamespaceTask,
		Digest:    streamspool.DigestStrings(ref.SessionID, ref.TaskID),
	}
	r.mu.Lock()
	partition := r.writers[logical]
	r.mu.Unlock()
	if partition != nil {
		partition.discardSnapshot.Store(true)
	}
	err := r.releasePartition(ctx, logical, partition)
	r.snapshots.forget(ref.SessionID, ref.TaskID)
	return err
}

// ReleaseSession permanently closes every Task partition owned by a closed
// Session and forgets its display snapshots.
func (r *Recorder) ReleaseSession(ctx context.Context, ref session.SessionRef) error {
	if r == nil {
		return nil
	}
	sessionID := strings.TrimSpace(ref.SessionID)
	if sessionID == "" {
		return nil
	}
	defer r.snapshots.forget(sessionID, "")
	type candidate struct {
		logical   streamspool.LogicalKey
		partition *recordingPartition
	}
	r.mu.Lock()
	partitions := make([]candidate, 0)
	for logical, partition := range r.writers {
		if partition != nil && partition.sessionID == sessionID {
			partition.discardSnapshot.Store(true)
			partitions = append(partitions, candidate{logical: logical, partition: partition})
		}
	}
	r.mu.Unlock()
	var joined error
	for _, item := range partitions {
		joined = errors.Join(joined, r.releasePartition(ctx, item.logical, item.partition))
	}
	return joined
}

// Close seals every remaining writer before the shared Store is closed.
func (r *Recorder) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	type candidate struct {
		logical   streamspool.LogicalKey
		partition *recordingPartition
	}
	r.mu.Lock()
	r.closed = true
	partitions := make([]candidate, 0, len(r.writers))
	for logical, partition := range r.writers {
		partitions = append(partitions, candidate{logical: logical, partition: partition})
	}
	r.mu.Unlock()
	var joined error
	for _, item := range partitions {
		joined = errors.Join(joined, r.releasePartition(ctx, item.logical, item.partition))
	}
	return errors.Join(joined, r.snapshots.close(ctx))
}

func (r *Recorder) releasePartition(ctx context.Context, logical streamspool.LogicalKey, p *recordingPartition) error {
	if r == nil || p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if !p.released && p.failure == nil {
		_ = r.enqueueLocked(p, outputWrite{seal: true})
	} else {
		p.mu.Unlock()
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskOutputReleaseTimeout)
	defer cancel()
	err := waitOutputDone(releaseCtx, p)
	if releaseCtx.Err() == nil {
		r.forgetPartition(logical, p)
	}
	return err
}

func (r *Recorder) forgetPartition(logical streamspool.LogicalKey, partition *recordingPartition) {
	if r == nil || partition == nil {
		return
	}
	r.mu.Lock()
	if r.writers[logical] == partition {
		delete(r.writers, logical)
	}
	r.mu.Unlock()
}

func cloneOutputEvent(in taskapi.OutputEvent) taskapi.OutputEvent {
	out := in
	if in.ExitCode != nil {
		code := *in.ExitCode
		out.ExitCode = &code
	}
	out.Event = session.CloneEvent(in.Event)
	return out
}

func (r *Recorder) logFailure(operation string, binding taskapi.OutputBinding, err error) {
	if r == nil || r.diagnostics == nil || err == nil {
		return
	}
	r.diagnostics.Warn("Control Task output trace unavailable", "operation", operation, "error", err)
}

var _ taskapi.OutputBinder = (*Recorder)(nil)
var _ taskapi.OutputObserver = (*boundRecorder)(nil)
