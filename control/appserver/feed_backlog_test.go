package appserver

import (
	"fmt"
	"testing"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

func TestFeedBrokerBatchesCommittedTextBehindLiveSubscriber(t *testing.T) {
	t.Parallel()
	broker, _ := newTestFeedBroker(t, nil, FeedBrokerConfig{})
	sub, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Subscription.Close()

	// Hold the unbuffered sync delivery until there is a real post-sync
	// backlog. The live target in the middle must still arrive separately.
	const count, target = 140, 70
	for seq := uint64(1); seq <= count; seq++ {
		e := projectedEnvelope(seq, fmt.Sprintf("message %d", seq))
		if seq == target {
			e.HandleID, e.RunID, e.TurnID = "handle", "run", "turn"
		}
		if err := broker.Publish(e); err != nil {
			t.Fatal(err)
		}
	}
	ch := sub.Subscription.Deliveries()
	assertFeedDelivery(t, ch, FeedDeliverySync)
	var seen, pages, first int
	var resume string
	for seen < count {
		d := assertFeedDelivery(t, ch, FeedDeliveryAppendPage)
		pages++
		n := len(d.Events)
		if n == 0 || n > 64 || d.NextCursor == "" || d.Events[n-1].Cursor != d.NextCursor {
			t.Fatalf("invalid append boundary on page %d (%d events)", pages, n)
		}
		for _, e := range d.Events {
			seen++
			if e.Position.Durable.Seq != uint64(seen) || e.Cursor == "" {
				t.Fatalf("wrong position at %d", seen)
			}
			if seen == target && (n != 1 || e.HandleID != "handle") {
				t.Fatal("live target merged into backlog")
			}
		}
		if pages == 1 {
			resume, first = d.NextCursor, seen
		}
	}
	if pages >= count/2 || seen != count {
		t.Fatalf("delivered %d messages in %d pages", seen, pages)
	}

	// A consumer resuming at the page cursor gets every following fact
	// once, regardless of how the new reader sizes its own backfill.
	resumed, err := broker.Subscribe(t.Context(), SubscribeRequest{SessionID: "session-1", Cursor: resume})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Subscription.Close()
	events := receiveFeedEvents(t, resumed.Subscription, count-first)
	if len(events) != count-first {
		t.Fatalf("unexpected resume length %d", len(events))
	}
	for i, e := range events {
		if e.Position.Durable.Seq != uint64(first+i+1) {
			t.Fatalf("wrong resumed position at %d", i)
		}
	}
	assertFeedDelivery(t, resumed.Subscription.Deliveries(), FeedDeliverySync)

	// Never wait to fill a page after catching up.
	if err := broker.Publish(projectedEnvelope(count+1, "last")); err != nil {
		t.Fatal(err)
	}
	d := assertFeedDelivery(t, ch, FeedDeliveryAppendPage)
	if len(d.Events) != 1 || eventstream.UpdateType(d.Events[0].Update) != eventstream.UpdateAgentMessage || d.Events[0].Position.Durable.Seq != count+1 {
		t.Fatal("last message was not delivered immediately")
	}
}
