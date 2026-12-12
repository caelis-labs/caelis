package appserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestFeedPublishDoesNotWaitForHistoryRebuild(t *testing.T) {
	broker, _ := newTestFeedBroker(t, nil, FeedBrokerConfig{})
	publish := func(id string) error {
		return broker.Publish(eventstream.Envelope{Kind: eventstream.KindNotice, SessionID: "session-1", TurnID: id, Notice: id})
	}
	if err := publish("first"); err != nil {
		t.Fatal(err)
	}
	// A history reader can hold this lock across spool I/O. The producer
	// must be able to commit the next record without waiting for that read.
	entry := broker.histories.Get(sessionSpoolGeneration(broker.key))
	entry.Lock()
	published := make(chan error, 1)
	go func() { published <- publish("second") }()
	select {
	case err := <-published:
		entry.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		entry.Unlock()
		t.Fatal("history indexing blocked the publisher")
	}
	if err := publish("third"); err != nil {
		t.Fatal(err)
	}
	result, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Subscription.Close()
	events, sync := collectHistoryWindow(t, result.Subscription)
	if len(events) != 2 || events[0].Notice != "second" || events[1].Notice != "third" || sync.HistoryBefore == "" {
		t.Fatalf("gap was not rebuilt from the spool: %+v", events)
	}
}

func collectHistoryWindow(t *testing.T, sub FeedSubscription) ([]eventstream.Envelope, FeedDelivery) {
	t.Helper()
	var events []eventstream.Envelope
	assembler := &FeedDeliveryAssembler{}
	for d := range sub.Deliveries() {
		page, _, err := assembler.AcceptPage(d)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, page...)
		if d.Kind == FeedDeliverySync {
			return events, d
		}
	}
	t.Fatalf("missing sync: %v", sub.Err())
	return nil, FeedDelivery{}
}

func TestFeedHistoryWindowsExactAndCanonical(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		t.Run(fmt.Sprint(canonical), func(t *testing.T) {
			var reader *checkpointPageReader
			var events []*session.Event
			if canonical {
				reader = &checkpointPageReader{}
				for n := range 40 {
					events = append(events, feedIdentifiedNarrative(uint64(n+1), fmt.Sprint(n), fmt.Sprint(n), fmt.Sprint(n)))
				}
				reader.setEvents(events...)
			}
			var broker *FeedBroker
			if canonical {
				broker, _ = newTestFeedBroker(t, reader, FeedBrokerConfig{})
			} else {
				broker, _ = newTestFeedBroker(t, nil, FeedBrokerConfig{})
			}
			if !canonical {
				for n := range 40 {
					env := eventstream.Envelope{Kind: eventstream.KindSessionUpdate, SessionID: "session-1", EventID: fmt.Sprint(n), TurnID: fmt.Sprint(n), Scope: eventstream.ScopeMain, Delivery: &eventstream.Delivery{Mode: eventstream.DeliveryTransient}, Update: eventstream.ContentChunk{SessionUpdate: eventstream.UpdateAgentMessage, MessageID: fmt.Sprint(n), Content: eventstream.TextContent{Type: "text", Text: fmt.Sprint(n)}}}
					if err := broker.Publish(env); err != nil {
						t.Fatal(err)
					}
				}
			}
			result, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryTurns: 16})
			if err != nil {
				t.Fatal(err)
			}
			defer result.Subscription.Close()
			recent, sync := collectHistoryWindow(t, result.Subscription)
			if len(recent) != 16 || recent[0].TurnID != "24" || recent[15].TurnID != "39" || sync.HistoryBefore == "" || sync.NextCursor == "" {
				t.Fatalf("recent=%d first=%s sync=%+v", len(recent), recent[0].TurnID, sync)
			}
			// Publish after the cut while older history is read on another subscription.
			if err := broker.Publish(eventstream.Envelope{Kind: eventstream.KindNotice, SessionID: "session-1", Notice: "live"}); err != nil {
				t.Fatal(err)
			}
			before := sync.HistoryBefore
			total := len(recent)
			for before != "" {
				older, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryBefore: before, HistoryTurns: 16})
				if err != nil {
					t.Fatal(err)
				}
				page, edge := collectHistoryWindow(t, older.Subscription)
				if edge.NextCursor != "" {
					t.Fatal("older window advanced live cursor")
				}
				if got := page[len(page)-1].TurnID; got != fmt.Sprint(39-total) {
					t.Fatalf("gap at %d: %s", total, got)
				}
				for range older.Subscription.Deliveries() {
					t.Fatal("finite window followed live output")
				}
				if err := older.Subscription.Err(); err != nil {
					t.Fatal(err)
				}
				older.Subscription.Close()
				total += len(page)
				before = edge.HistoryBefore
			}
			if total != 40 {
				t.Fatalf("total=%d", total)
			}
			live := assertFeedDelivery(t, result.Subscription.Deliveries(), FeedDeliveryAppendPage)
			if len(live.Events) != 1 || live.Events[0].Notice != "live" {
				t.Fatal("lost or duplicated live output")
			}
		})
	}
}

func TestFeedHistoryRejectsForeignIncarnationAndLiveCursor(t *testing.T) {
	broker, codec := newTestFeedBroker(t, nil, FeedBrokerConfig{})
	for n := range 3 {
		if err := broker.Publish(eventstream.Envelope{Kind: eventstream.KindNotice, SessionID: "session-1", TurnID: fmt.Sprint(n), Notice: "row"}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Subscription.Close()
	_, sync := collectHistoryWindow(t, result.Subscription)
	if _, err := codec.Decode("session-1", sync.HistoryBefore); err == nil {
		t.Fatal("history accepted as live cursor")
	}
	other, _ := newTestFeedBroker(t, nil, FeedBrokerConfig{})
	if _, err := other.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryBefore: sync.HistoryBefore}); err == nil {
		t.Fatal("foreign spool incarnation accepted")
	}
}

func TestFeedHistoryLateApprovalRetainsOriginalTurn(t *testing.T) {
	reader := &checkpointPageReader{}
	reader.setEvents(
		feedIdentifiedNarrative(1, "message-1", "turn-1", "first turn"),
		feedIdentifiedNarrative(2, "message-2", "turn-2", "second turn"),
		&session.Event{ID: "late-review", Seq: 3, Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal,
			Approval: &session.ApprovalRecord{Status: session.ApprovalRecordResolved, TurnID: "turn-1", ToolCallID: "call-1", Approved: true, ReviewText: "approved"}},
	)
	broker, _ := newTestFeedBroker(t, reader, FeedBrokerConfig{})
	result, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", HistoryTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Subscription.Close()
	events, _ := collectHistoryWindow(t, result.Subscription)
	if len(events) != 3 || events[0].TurnID != "turn-1" || events[2].ApprovalReview == nil {
		t.Fatalf("late decision lost its original Turn: %#v", events)
	}
}

type retryApprovalReader struct {
	checkpointPageReader
	metadataAfter []uint64
	readError     error
}

func (r *retryApprovalReader) EventMetadataPage(_ context.Context, req session.EventPageRequest) (session.EventMetadataPage, error) {
	r.metadataAfter = append(r.metadataAfter, req.AfterSeq)
	anchors := []session.EventMetadata{
		{Seq: 1, HasScope: true, TurnID: "a"},
		{Seq: 2, HasScope: true, TurnID: "b"},
		{Seq: 3, HasScope: true, TurnID: "c"},
		{Seq: 4, ReviewedApproval: true},
	}
	return session.EventMetadataPage{Events: anchors[req.AfterSeq:], NextSeq: 4}, nil
}

func (r *retryApprovalReader) EventsPage(ctx context.Context, req session.EventPageRequest) (session.EventPage, error) {
	if req.AfterSeq == 3 && req.ThroughSeq == 4 && r.readError != nil {
		err := r.readError
		r.readError = nil
		return session.EventPage{}, err
	}
	return r.checkpointPageReader.EventsPage(ctx, req)
}

func TestFeedHistoryRetriesAtFailedApproval(t *testing.T) {
	unavailable := errors.New("approval unavailable")
	reader := &retryApprovalReader{readError: unavailable}
	reader.setEvents(
		feedIdentifiedNarrative(1, "first", "a", "outside window"),
		feedIdentifiedNarrative(2, "second", "b", "reviewed turn"),
		feedIdentifiedNarrative(3, "third", "c", "latest"),
		&session.Event{ID: "review", Seq: 4, Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal,
			Approval: &session.ApprovalRecord{Status: session.ApprovalRecordResolved, TurnID: "b", ToolCallID: "call", Approved: true, ReviewText: "approved"}},
	)
	broker, _ := newTestFeedBroker(t, reader, FeedBrokerConfig{})
	req := SubscribeRequest{SessionID: "session-1", HistoryTurns: 1}
	if _, err := broker.Subscribe(t.Context(), req); !errors.Is(err, unavailable) {
		t.Fatalf("first attempt = %v", err)
	}
	result, err := broker.Subscribe(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Subscription.Close()
	events, _ := collectHistoryWindow(t, result.Subscription)
	if !slices.Equal(reader.metadataAfter, []uint64{0, 3}) || len(events) != 3 ||
		events[0].TurnID != "b" || events[1].TurnID != "c" || events[2].ApprovalReview == nil {
		t.Fatalf("metadata cursors = %v, window = %#v", reader.metadataAfter, events)
	}
}
