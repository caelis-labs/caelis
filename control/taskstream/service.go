package taskstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/control/history"
	"github.com/caelis-labs/caelis/control/streamspool"
)

const (
	maxDeliveryRecords    = 256
	maxDeliveryBytes      = 1 << 20
	maxReplacementRecords = 8192
	maxReplacementBytes   = 32 << 20
	fallbackPollInterval  = 50 * time.Millisecond
)

type Authorizer interface {
	AuthorizeTaskStream(context.Context, Principal, string) error
}

// SessionLoader supplies the durable parent Session required to reload one
// exact child endpoint through ACP session/load.
type SessionLoader interface {
	LoadSession(context.Context, session.LoadSessionRequest) (session.LoadedSession, error)
}

type Config struct {
	// RetainObservation pins the child producer owner while a Task reader is attached.
	// It does not subscribe to the parent Session feed or start a prompt.
	RetainObservation func(session.SessionRef) (func(), error)
	Tasks             task.Store
	Spool             streamspool.Store
	Recorder          *Recorder
	Sessions          SessionLoader
	Directory         *DirectoryIndex
	SubagentHistory   task.HistoryRunner
	Authorizer        Authorizer
	Secret            []byte
}

type service struct {
	histories         history.Cache
	retainObservation func(session.SessionRef) (func(), error)
	tasks             task.Store
	spool             streamspool.Store
	recorder          *Recorder
	historyLoads      singleflight.Group
	sessions          SessionLoader
	subagentHistory   task.HistoryRunner
	directory         *DirectoryIndex
	authorizer        Authorizer
	cursors           cursorCodec
}

func New(config Config) (Service, error) {
	if config.Tasks == nil || config.Authorizer == nil {
		return nil, fmt.Errorf("taskstream: tasks and authorizer are required")
	}
	if len(config.Secret) < 32 {
		return nil, fmt.Errorf("taskstream: cursor secret must be at least 32 bytes")
	}
	return &service{
		retainObservation: config.RetainObservation,
		tasks:             config.Tasks, spool: config.Spool, recorder: config.Recorder, sessions: config.Sessions,
		subagentHistory: config.SubagentHistory, directory: config.Directory,
		authorizer: config.Authorizer, cursors: cursorCodec{secret: append([]byte(nil), config.Secret...)},
	}, nil
}

func (s *service) List(ctx context.Context, principal Principal, req ListRequest) (ListResult, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if err := s.authorize(ctx, principal, sessionID); err != nil {
		return ListResult{}, err
	}
	entries, err := s.tasks.ListSession(ctx, session.SessionRef{SessionID: sessionID})
	if err != nil {
		return ListResult{}, err
	}
	result := ListResult{Tasks: make([]TaskDescriptor, 0, len(entries))}
	for _, entry := range entries {
		if entry != nil && strings.TrimSpace(entry.Session.SessionID) == sessionID {
			result.Tasks = append(result.Tasks, descriptorFromEntry(entry))
		}
	}
	return result, nil
}

type exactSource struct {
	key    streamspool.Key
	offset streamspool.Offset
	seq    uint64
	bounds streamspool.Bounds
}

func (s *service) Events(ctx context.Context, principal Principal, req ReadRequest) (ReadResult, error) {
	entry, point, cursorPresent, err := s.prepare(ctx, principal, req)
	if err != nil {
		return ReadResult{}, err
	}
	if entry.Kind == task.KindSubagent {
		release, err := s.retainChildObservation(entry.Session)
		if err != nil {
			return ReadResult{}, err
		}
		defer release()
		result, _, err := s.childRead(ctx, entry, point, cursorPresent)
		return result, err
	}
	if s.recorder != nil {
		if err := s.recorder.Flush(ctx, task.Ref{SessionID: entry.Session.SessionID, TaskID: entry.TaskID}); err != nil {
			return ReadResult{}, err
		}
	}
	source, exact, err := s.selectExact(ctx, entry, point, cursorPresent)
	if err != nil {
		return ReadResult{}, err
	}
	if !exact {
		deliveries, fallbackErr := s.fallbackDeliveries(ctx, entry)
		return ReadResult{Deliveries: deliveries, ActivityID: descriptorFromEntry(entry).ActivityID}, fallbackErr
	}
	records, next, err := s.readAvailable(ctx, entry, source)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ReadResult{}, ctxErr
		}
		deliveries, fallbackErr := s.fallbackDeliveries(ctx, entry)
		return ReadResult{Deliveries: deliveries, ActivityID: descriptorFromEntry(entry).ActivityID}, fallbackErr
	}
	boundary, err := s.cursors.encode(entry.Session.SessionID, entry.TaskID, next)
	if err != nil {
		return ReadResult{}, err
	}
	return ReadResult{Deliveries: []Delivery{{
		Kind: DeliveryAppendPage, Source: SourceExact, Records: records,
		NextCursor: boundary, ActivityID: descriptorFromEntry(entry).ActivityID,
	}}, ActivityID: descriptorFromEntry(entry).ActivityID}, nil
}

func (s *service) Subscribe(ctx context.Context, principal Principal, req SubscribeRequest) (SubscribeResult, error) {
	if err := history.ValidateRequest(req.Cursor, req.HistoryBefore, req.HistoryTurns); err != nil {
		return SubscribeResult{}, err
	}

	entry, point, cursorPresent, err := s.prepare(ctx, principal, ReadRequest{
		SessionID: req.SessionID, TaskID: req.TaskID, Cursor: req.Cursor,
	})
	if err != nil {
		return SubscribeResult{}, err
	}
	if entry.Kind == task.KindSubagent {
		release, err := s.retainChildObservation(entry.Session)
		if err != nil {
			return SubscribeResult{}, err
		}
		sub := newSubscription(ctx)
		go func() {
			defer release()
			s.forwardChild(sub, entry, point, cursorPresent, req.Follow, req.HistorySnapshot, req)
		}()
		return SubscribeResult{Subscription: sub}, nil
	}
	if req.Preview && entry.Kind == task.KindCommand && !cursorPresent && req.HistoryBefore == "" {
		sub := newSubscription(ctx)
		sub.preview = true
		if p := s.recorder.commandPartition(entry); p != nil {
			go s.forwardPreview(sub, entry, p)
		} else {
			go s.forwardFallback(sub, entry, nil)
		}
		return SubscribeResult{Subscription: sub}, nil
	}
	if req.HistoryBefore != "" {
		return SubscribeResult{}, errorcode.New(errorcode.InvalidArgument, "Earlier history requires a child Task")
	}
	source, exact, err := s.selectExact(ctx, entry, point, cursorPresent)
	if err != nil {
		return SubscribeResult{}, err
	}
	sub := newSubscription(ctx)
	if !exact {
		go s.forwardFallback(sub, entry, nil)
		return SubscribeResult{Subscription: sub}, nil
	}
	go s.forwardExact(sub, entry, source, req.Follow)
	return SubscribeResult{Subscription: sub}, nil
}

func (s *service) forwardExact(sub *subscription, entry *task.Entry, source exactSource, follow bool) (restart bool) {
	reader, err := s.spool.Reader(sub.ctx, source.key, source.offset)
	if err != nil {
		s.forwardFallback(sub, entry, err)
		return false
	}
	defer reader.Close()
	defer func() {
		if !restart {
			sub.finish(nil)
		}
	}()
	point := cursorPoint{Key: source.key, Offset: source.offset, Sequence: source.seq}
	for {
		raw, readErr := reader.Next(sub.ctx)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && follow && entry.Kind == task.KindSubagent {
				key, _, resolveErr := s.spool.Resolve(sub.ctx, source.key.LogicalKey)
				if resolveErr == nil && key != source.key {
					_ = reader.Close()
					return true
				}
			}
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, context.Canceled) {
				sub.finish(nil)
				return false
			}
			_ = reader.Close()
			s.forwardFallback(sub, entry, readErr)
			return false
		}
		record, next, decodeErr := s.projectSpoolRecord(entry, raw, point)
		if decodeErr != nil {
			_ = reader.Close()
			s.forwardFallback(sub, entry, decodeErr)
			return false
		}
		point = next
		if !sub.deliver(Delivery{
			Kind: DeliveryAppendPage, Source: SourceExact,
			Records: []Record{record}, NextCursor: record.Cursor,
			ActivityID: record.Task.ActivityID,
		}) {
			return false
		}
		if record.Frame != nil && record.Frame.Closed && (!follow || entry.Kind != task.KindSubagent) {
			sub.finish(nil)
			return false
		}
	}
}

func (s *service) forwardFallback(sub *subscription, entry *task.Entry, exactErr error) {
	if sub == nil {
		return
	}
	if entry != nil && entry.Kind == task.KindSubagent {
		sub.finish(s.exactReadError(exactErr))
		return
	}
	if ctxErr := sub.ctx.Err(); ctxErr != nil {
		sub.finish(ctxErr)
		return
	}
	current := task.CloneEntry(entry)
	if current != nil && current.Running {
		descriptor := descriptorFromEntry(current)
		if !sub.deliver(Delivery{
			Kind: DeliveryStatus, Source: SourceStatus,
			Records: []Record{{Sequence: 1, Task: descriptor}}, ActivityID: descriptor.ActivityID,
		}) {
			sub.finish(sub.ctx.Err())
			return
		}
		interval := fallbackPollInterval
		var changed <-chan struct{}
		if current.Kind == task.KindCodeMode && s.directory != nil {
			// There are no script deltas. Wake on committed status changes and
			// retain a slow reconciliation tick for a missed notification.
			var release func()
			_, changed, _, release = s.directory.subscribe(current.Session.SessionID)
			defer release()
			interval = 2 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for first := true; current.Running; first = false {
			if sub.preview && exactErr == nil {
				if p := s.recorder.commandPartition(current); p != nil {
					s.forwardPreview(sub, current, p)
					return
				}
			}
			// Register before rereading to close the initial lookup race.
			if !first || changed == nil {
				select {
				case <-sub.ctx.Done():
					sub.finish(sub.ctx.Err())
					return
				case <-ticker.C:
				case <-changed:
				}
			}
			loaded, loadErr := s.tasks.Get(sub.ctx, current.TaskID)
			if loadErr != nil {
				sub.finish(errors.Join(s.exactReadError(exactErr), loadErr))
				return
			}
			if loaded == nil || loaded.Session.SessionID != current.Session.SessionID {
				sub.finish(errorcode.New(errorcode.PermissionDenied, "taskstream: Task moved outside the authorized session"))
				return
			}
			current = task.CloneEntry(loaded)
		}
	}
	var deliveries []Delivery
	var err error
	if sub.preview {
		tail := commandPreview{frame: terminalCommandFallbackFrame(current)}
		tail.appendText(tail.frame.Text)
		frame := tail.snapshot()
		deliveries, err = replacementDeliveries(current, []Record{{Sequence: 1, Task: descriptorForFrame(current, frame), Frame: &frame}})
	} else {
		deliveries, err = s.fallbackDeliveries(sub.ctx, current)
	}
	if err != nil {
		sub.finish(errors.Join(s.exactReadError(exactErr), err))
		return
	}
	for _, delivery := range deliveries {
		if !sub.deliver(delivery) {
			sub.finish(sub.ctx.Err())
			return
		}
	}
	sub.finish(nil)
}

func (s *service) prepare(ctx context.Context, principal Principal, req ReadRequest) (*task.Entry, cursorPoint, bool, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	taskID := strings.TrimSpace(req.TaskID)
	if err := s.authorize(ctx, principal, sessionID); err != nil {
		return nil, cursorPoint{}, false, err
	}
	if taskID == "" {
		return nil, cursorPoint{}, false, errorcode.New(errorcode.InvalidArgument, "taskstream: task_id is required")
	}
	entry, err := s.tasks.Get(ctx, taskID)
	if err != nil {
		return nil, cursorPoint{}, false, err
	}
	if entry == nil || strings.TrimSpace(entry.Session.SessionID) != sessionID {
		return nil, cursorPoint{}, false, errorcode.New(errorcode.PermissionDenied, "taskstream: task is not visible in this session")
	}
	if expected := strings.TrimSpace(req.ExpectedActivityID); expected != "" && expected != descriptorFromEntry(entry).ActivityID {
		return nil, cursorPoint{}, false, errorcode.New(errorcode.Conflict, "taskstream: Task activity changed before history read")
	}
	point, present, err := s.cursors.decode(sessionID, taskID, req.Cursor)
	if err != nil {
		return nil, cursorPoint{}, present, errorcode.Wrap(errorcode.InvalidArgument, "taskstream: invalid cursor", err)
	}
	return task.CloneEntry(entry), point, present, nil
}

func (s *service) selectExact(ctx context.Context, entry *task.Entry, point cursorPoint, cursorPresent bool) (exactSource, bool, error) {
	if s.spool == nil {
		return exactSource{}, false, nil
	}
	if cursorPresent {
		bounds, err := s.spool.Bounds(ctx, point.Key)
		if err != nil || point.Offset < bounds.Low || point.Offset > bounds.High {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return exactSource{}, false, ctxErr
			}
			// The signed cursor proved its product identity, but the spool is
			// cache-only. Missing, expired, poisoned, or cross-epoch bytes select
			// one atomic authoritative replacement instead of making the cursor a
			// second availability authority.
			return exactSource{}, false, nil
		}
		if bounds.State == streamspool.StatePoisoned || bounds.State == streamspool.StateStoreClosed || bounds.State == streamspool.StateEmptyTerminal {
			return exactSource{}, false, nil
		}
		return exactSource{key: point.Key, offset: point.Offset, seq: point.Sequence, bounds: bounds}, true, nil
	}
	logical := streamspool.LogicalKey{
		Namespace: streamspool.NamespaceTask,
		Digest:    streamspool.DigestStrings(entry.Session.SessionID, entry.TaskID),
	}
	key, bounds, err := s.spool.Resolve(ctx, logical)
	if err == nil {
		// A fully reclaimed partition still owns a live writer, but has no
		// display history to serve. A new reader must use authoritative recovery;
		// an empty origin (Low == High == 0) can still receive its first output.
		if bounds.Low > 0 && bounds.Low == bounds.High {
			return exactSource{}, false, nil
		}
		if !bounds.OriginComplete || bounds.State == streamspool.StatePoisoned ||
			bounds.State == streamspool.StateStoreClosed || bounds.State == streamspool.StateEmptyTerminal {
			return exactSource{}, false, nil
		}
		return exactSource{key: key, offset: bounds.Low, seq: uint64(bounds.Low), bounds: bounds}, true, nil
	}
	return exactSource{}, false, nil
}

func (s *service) readAvailable(ctx context.Context, entry *task.Entry, source exactSource) ([]Record, cursorPoint, error) {
	point := cursorPoint{Key: source.key, Offset: source.offset, Sequence: source.seq}
	if source.offset == source.bounds.High {
		return nil, point, nil
	}
	reader, err := s.spool.Reader(ctx, source.key, source.offset)
	if err != nil {
		return nil, point, s.exactReadError(err)
	}
	defer reader.Close()
	records := make([]Record, 0, min(maxDeliveryRecords, int(source.bounds.High-source.offset)))
	encodedBytes := 0
	for point.Offset < source.bounds.High && len(records) < maxDeliveryRecords {
		raw, readErr := reader.Next(ctx)
		if readErr != nil {
			return nil, point, s.exactReadError(readErr)
		}
		record, next, decodeErr := s.projectSpoolRecord(entry, raw, point)
		if decodeErr != nil {
			return nil, point, decodeErr
		}
		rawRecord, marshalErr := json.Marshal(record)
		if marshalErr != nil {
			return nil, point, marshalErr
		}
		if len(records) > 0 && encodedBytes+len(rawRecord) > maxDeliveryBytes {
			break
		}
		if len(rawRecord) > maxDeliveryBytes {
			return nil, point, errorcode.New(errorcode.ResourceExhausted, "taskstream: Task record exceeds delivery limit")
		}
		records = append(records, record)
		encodedBytes += len(rawRecord)
		point = next
	}
	return records, point, nil
}

func (s *service) projectSpoolRecord(entry *task.Entry, raw streamspool.Record, point cursorPoint) (Record, cursorPoint, error) {
	if raw.Type != taskOutputRecordType || raw.Offset != point.Offset {
		return Record{}, point, errorcode.New(errorcode.Unavailable, "taskstream: cached Task record is invalid")
	}
	var recorded recordedTaskOutput
	if err := json.Unmarshal(raw.Payload, &recorded); err != nil {
		return Record{}, point, errorcode.Wrap(errorcode.Unavailable, "taskstream: decode cached Task record", err)
	}
	point.Offset++
	point.Sequence++
	cursor, err := s.cursors.encode(entry.Session.SessionID, entry.TaskID, point)
	if err != nil {
		return Record{}, point, err
	}
	descriptor := descriptorFromEntry(entry)
	if recorded.ActivityID != "" {
		descriptor.ActivityID = strings.TrimSpace(recorded.ActivityID)
	}
	if recorded.TerminalID != "" && descriptor.Kind != task.KindSubagent {
		descriptor.CurrentTurnID = strings.TrimSpace(recorded.TerminalID)
	}
	event := recorded.Event
	if event.State != "" {
		descriptor.State = task.State(event.State)
	}
	descriptor.Running = event.Running && !task.IsTerminalState(task.State(event.State))
	if !event.OccurredAt.IsZero() {
		descriptor.UpdatedAt = event.OccurredAt
	}
	frame := Frame{
		TerminalID: recorded.TerminalID,
		StopReason: event.StopReason, Reason: event.Reason,
		Text: event.Text, State: event.State, ActivityID: recorded.ActivityID,
		Running: event.Running, Closed: event.Closed, ExitCode: event.ExitCode,
		Event: session.CloneEvent(event.Event), UpdatedAt: event.OccurredAt,
	}
	frame.setScriptObservation(entry, event.ScriptCompletion)
	imageSessionID := entry.Session.SessionID
	if entry.Kind == task.KindSubagent && frame.Event != nil && frame.Event.SessionID == taskHistoryChildSessionID(entry) {
		imageSessionID = frame.Event.SessionID
	}
	return Record{
		ImageSessionID: imageSessionID, Cursor: cursor, Generation: hex.EncodeToString(point.Key.Epoch[:]), Sequence: point.Sequence,
		Task: descriptor, Frame: &frame,
	}, point, nil
}

func (s *service) fallbackDeliveries(ctx context.Context, entry *task.Entry) ([]Delivery, error) {
	descriptor := descriptorFromEntry(entry)
	if entry.Running {
		return []Delivery{{Kind: DeliveryStatus, Source: SourceStatus, Records: []Record{{Sequence: 1, Task: descriptor}}, ActivityID: descriptor.ActivityID}}, nil
	}
	if entry.Kind == task.KindSubagent {
		return nil, errorcode.New(errorcode.Unavailable, "Child output history is unavailable")
	}
	frame := terminalCommandFallbackFrame(entry)
	return replacementDeliveries(entry, []Record{{
		Sequence: 1, Task: descriptorForFrame(entry, frame), Frame: &frame,
	}})
}

func replacementDeliveries(entry *task.Entry, records []Record) ([]Delivery, error) {
	if len(records) > maxReplacementRecords {
		return nil, errorcode.New(errorcode.ResourceExhausted, "taskstream: replacement exceeds record limit")
	}
	totalBytes := 0
	encoded := make([][]byte, len(records))
	for i, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		if len(raw) > maxDeliveryBytes || totalBytes+len(raw) > maxReplacementBytes {
			return nil, errorcode.New(errorcode.ResourceExhausted, "taskstream: replacement exceeds byte limit")
		}
		encoded[i] = raw
		totalBytes += len(raw)
	}
	digest := sha256.New()
	_, _ = digest.Write([]byte(strings.TrimSpace(entry.TaskID)))
	for _, raw := range encoded {
		_, _ = digest.Write(raw)
	}
	snapshotID := hex.EncodeToString(digest.Sum(nil))
	descriptor := descriptorFromEntry(entry)
	deliveries := []Delivery{{Kind: DeliveryReplaceBegin, Source: SourceReplacement, SnapshotID: snapshotID, ActivityID: descriptor.ActivityID}}
	page := uint32(0)
	for start := 0; start < len(records); {
		end := start
		pageBytes := 0
		for end < len(records) && end-start < maxDeliveryRecords {
			if end > start && pageBytes+len(encoded[end]) > maxDeliveryBytes {
				break
			}
			pageBytes += len(encoded[end])
			end++
		}
		deliveries = append(deliveries, Delivery{
			Kind: DeliveryReplacePage, Source: SourceReplacement, SnapshotID: snapshotID,
			Page: page, Records: append([]Record(nil), records[start:end]...), ActivityID: descriptor.ActivityID,
		})
		page++
		start = end
	}
	deliveries = append(deliveries, Delivery{Kind: DeliveryReplaceEnd, Source: SourceReplacement, SnapshotID: snapshotID, Page: page, ActivityID: descriptor.ActivityID})
	return deliveries, nil
}

func terminalCommandFallbackFrame(entry *task.Entry) Frame {
	descriptor := descriptorFromEntry(entry)
	text := strings.TrimSpace(mapString(entry.Result, "result"))
	if text == "" {
		text = strings.TrimSpace(mapString(entry.Result, "error"))
	}
	// Code Mode already persists the original typed result. Use those same
	// bytes on fallback as on the producer stream.
	if entry.Kind == task.KindCodeMode {
		if raw := mapString(entry.Result, "tool_result_json"); raw != "" {
			text = raw
		}
	}
	var exitCode *int
	if code, ok := integerValue(entry.Result["exit_code"]); ok {
		exitCode = &code
	}
	frame := Frame{
		TerminalID: descriptor.CurrentTurnID,
		Text:       text, State: string(entry.State), Closed: true, ExitCode: exitCode, UpdatedAt: entry.UpdatedAt,
	}
	frame.setScriptObservation(entry, "")
	return frame
}

func integerValue(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), int64(int(typed)) == typed
	case float64:
		return int(typed), float64(int(typed)) == typed
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil && int64(int(parsed)) == parsed
	default:
		return 0, false
	}
}

func (s *service) exactReadError(err error) error {
	if err == nil {
		err = streamspool.ErrUnavailable
	}
	return errorcode.Wrap(errorcode.Unavailable, "taskstream: exact cached history is unavailable", err)
}

func descriptorForFrame(entry *task.Entry, frame Frame) TaskDescriptor {
	descriptor := descriptorFromEntry(entry)
	if activityID := strings.TrimSpace(frame.ActivityID); activityID != "" {
		descriptor.ActivityID = activityID
	}
	if state := strings.TrimSpace(frame.State); state != "" {
		descriptor.State = task.State(state)
	}
	descriptor.Running = frame.Running && !task.IsTerminalState(task.State(frame.State))
	if turnID := strings.TrimSpace(frame.TerminalID); turnID != "" {
		descriptor.CurrentTurnID = turnID
	}
	if !frame.UpdatedAt.IsZero() {
		descriptor.UpdatedAt = frame.UpdatedAt
	}
	return descriptor
}

func (s *service) authorize(ctx context.Context, principal Principal, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errorcode.New(errorcode.InvalidArgument, "taskstream: session_id is required")
	}
	return s.authorizer.AuthorizeTaskStream(ctx, principal, sessionID)
}

func descriptorFromEntry(entry *task.Entry) TaskDescriptor {
	if entry == nil {
		return TaskDescriptor{}
	}
	parentCall := firstString(mapString(entry.Metadata, "parent_call"), mapString(entry.Spec, "parent_call"))
	parentTool := firstString(mapString(entry.Metadata, "parent_tool"), mapString(entry.Spec, "parent_tool"))
	if parentTool == "" {
		switch entry.Kind {
		case task.KindSubagent:
			parentTool = names.StartThread
		case task.KindCommand:
			parentTool = names.RunCommand
		}
	}
	descriptor := TaskDescriptor{
		Model:     descriptorModelFromEntry(entry),
		SessionID: strings.TrimSpace(entry.Session.SessionID), TaskID: strings.TrimSpace(entry.TaskID),
		Handle:      firstString(entry.Handle, mapString(entry.Metadata, "handle"), mapString(entry.Spec, "handle"), entry.TaskID),
		AgentHandle: firstString(mapString(entry.Metadata, "agent"), mapString(entry.Spec, "agent")),
		Kind:        entry.Kind, Title: strings.TrimSpace(entry.Title), State: entry.State, Running: entry.Running,
		SupportsInput: entry.Kind == task.KindCommand && entry.SupportsInput, SupportsCancel: (entry.Kind == task.KindCommand || entry.Kind == task.KindCodeMode) && entry.SupportsCancel,
		ParentTool:    ParentTool{ToolCallID: parentCall, ToolName: parentTool},
		ParticipantID: firstString(mapString(entry.Metadata, "agent_id"), mapString(entry.Spec, "agent_id")),
		ActivityID:    firstString(mapString(entry.Metadata, "child_activity_id"), mapString(entry.Spec, "child_activity_id")),
		CurrentTurnID: firstString(mapString(entry.Metadata, "turn_id"), mapString(entry.Spec, "turn_id"), entry.Terminal.TerminalID),
		UpdatedAt:     entry.UpdatedAt,
	}
	if usage := entry.ContextUsage; usage != nil {
		if usage.Invocation.Model != "" {
			descriptor.Model = usage.Invocation.Model
		}
		descriptor.ContextUsed = usage.Snapshot.Used
		descriptor.ContextSize = usage.Snapshot.Size
	}
	return descriptor
}

func mapString(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

func firstString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

var _ Service = (*service)(nil)

// The frozen Spawn target is persisted by Runtime, so this display remains
// independent of current Host model preferences and parent usage.
func descriptorModelFromEntry(entry *task.Entry) string {
	if entry == nil || entry.Kind != task.KindSubagent {
		return ""
	}
	raw, err := json.Marshal(entry.Spec["target"])
	if err != nil {
		return ""
	}
	var target task.Target
	if json.Unmarshal(raw, &target) != nil {
		return ""
	}
	return target.Placement.Model
}
