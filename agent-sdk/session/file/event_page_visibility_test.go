package file

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestEventPagesReuseOnlyValidatedInvisibleRuns(t *testing.T) {
	t.Parallel()
	writer, active := newEventPageIndexFixture(t, 1)
	ref, ctx := active.SessionRef, t.Context()
	var events []*session.Event
	for i := 2; i <= 146; i++ {
		visibility := session.VisibilityJournal
		switch i {
		case 48:
			visibility = session.VisibilityMirror
		case 95, 146:
			visibility = session.VisibilityCanonical
		}
		events = append(events, &session.Event{
			ID: fmt.Sprintf("journal-%d", i), Type: session.EventTypeLifecycle, Visibility: visibility,
			Lifecycle: &session.EventLifecycle{Status: "running", Reason: strings.Repeat("h", 5100)},
		})
	}
	if _, err := writer.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, Events: events}); err != nil {
		t.Fatal(err)
	}
	reader := newLogicalTestStore(t, Config{RootDir: writer.rootDir})
	reader.eventLogCacheMaxBytes = 128
	if e, err := reader.EventReceipt(ctx, ref, "journal-146"); err != nil || e == nil {
		t.Fatalf("warm receipt: %v", err)
	}
	// The new tail is not covered by the earlier receipt.
	appendLifecycleEvents(t, writer, ref, 146, 1)
	var reads int
	reader.eventPageLineRead = func(string, int, int64) { reads++ }
	all, err := writer.EventsPage(ctx, session.EventPageRequest{SessionRef: ref, Visibility: session.EventPageAllDurable, Limit: 200})
	if err != nil || len(all.Events) != 147 {
		t.Fatalf("all events: %d, %v", len(all.Events), err)
	}
	check := func(req session.EventPageRequest) {
		t.Helper()
		req.SessionRef = ref
		reads = 0
		actual, err := reader.EventsPage(ctx, req)
		want := session.PageEvents(all.Events, req)
		if err != nil || !reflect.DeepEqual(actual, want) {
			t.Fatalf("%+v: got %d events through %d more=%v err=%v, want %d through %d more=%v", req, len(actual.Events), actual.NextSeq, actual.HasMore, err, len(want.Events), want.NextSeq, want.HasMore)
		}
	}
	for _, vis := range []session.EventPageVisibility{session.EventPageClientReplay, session.EventPageCanonical} {
		check(session.EventPageRequest{Visibility: vis, ThroughSeq: 147})
		if reads >= 70 {
			t.Fatalf("%s: decoded %d records despite validated journal", vis, reads)
		}
		for _, cut := range [][2]uint64{{0, 26}, {5, 43}, {47, 125}, {60, 0}, {91, 134}, {145, 0}} {
			check(session.EventPageRequest{Visibility: vis, AfterSeq: cut[0], ThroughSeq: cut[1], Limit: 1})
		}
	}
	check(session.EventPageRequest{Visibility: session.EventPageAllDurable, Limit: 200})
	if reads != 147 {
		t.Fatalf("all durable must still read each event: %d", reads)
	}

	// Replace the physical log without changing the high-water record. The
	// first hidden event now has a client projection at the same sequence.
	doc, err := writer.resolveWritePath(active)
	if err != nil {
		t.Fatal(err)
	}
	path := eventLogPath(doc)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"visibility":"journal"`), []byte(`"visibility":"canonical"`), 1)
	if err := os.WriteFile(path+".replacement", raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".replacement", path); err != nil {
		t.Fatal(err)
	}
	all.Events[1].Visibility = session.VisibilityCanonical
	check(session.EventPageRequest{Visibility: session.EventPageClientReplay})

}

func TestInvisibleRunsExcludeReviewedApproval(t *testing.T) {
	var gaps hiddenEventRuns
	for seq := uint64(1); seq <= 3; seq++ {
		event := &session.Event{Seq: seq, Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal}
		if seq == 2 {
			event.Approval = &session.ApprovalRecord{Status: session.ApprovalRecordResolved, ToolCallID: "call", ReviewText: "review", TurnID: "original"}
			if !session.IsClientReplayEvent(event) {
				t.Fatal("missing reviewed approval in fixture")
			}
		}
		gaps.add(event, eventAppendRecord{offset: int64(seq-1) * eventLogReadBufferSize, length: eventLogReadBufferSize})
	}
	if len(gaps.runs) != 0 {
		t.Fatal("skipped across reviewed approval")
	}
}
