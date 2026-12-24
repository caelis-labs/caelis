package taskstream

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/history"
	"github.com/caelis-labs/caelis/control/streamspool"
)

// ReplaceTaskHistoryStream queues one producer replay boundary and joins its
// consumer before returning. Later live callbacks keep their bounded queue and
// never wait for this reader's I/O. Only the complete incarnation is published.
func (o *boundRecorder) ReplaceTaskHistoryStream(ctx context.Context, source task.HistorySource) error {
	return o.replaceHistory(ctx, source, false)
}
func (o *boundRecorder) replaceHistory(ctx context.Context, source task.HistorySource, partial bool) error {
	if source == nil {
		return fmt.Errorf("taskstream: history source is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if o == nil || o.partition == nil {
		return nil
	}
	barrier := make(chan error, 1)
	item := outputWrite{replace: true, barrier: barrier}
	item.stream = func(logical streamspool.LogicalKey) error {
		o.recorder.compactMu.Lock()
		defer o.recorder.compactMu.Unlock()
		var window history.Transcript
		if err := source(ctx, func(event *session.Event) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			window.Append(event)
			return nil
		}); err != nil {
			return err
		}
		var records []streamspool.Record
		for _, event := range window.Events() {
			record, err := historyOutputRecord(o.binding.ActivityID, event)
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		return o.recorder.replacePartition(o.partition, logical, records, partial || window.Trimmed())
	}
	if err := o.recorder.enqueue(o.partition, item); err != nil {
		return err
	}
	// Even a cancelled caller must not release its source while the writer is
	// still reading it. The source and append operations receive that context.
	return <-barrier
}

func historyOutputRecord(activityID string, event *session.Event) (streamspool.Record, error) {
	terminalID := ""
	if event.Scope != nil {
		terminalID = event.Scope.TurnID
	}
	payload, err := json.Marshal(recordedTaskOutput{TerminalID: terminalID, ActivityID: activityID, Event: task.OutputEvent{Event: event, OccurredAt: event.Time}})
	return streamspool.Record{Type: taskOutputRecordType, OccurredAt: event.Time, Payload: payload}, err
}
