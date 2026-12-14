package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func testBoundCall(ref session.SessionRef, id string) *session.Event {
	return &session.Event{ID: id, Type: session.EventTypeToolCall, Visibility: session.VisibilityMirror,
		Scope: &session.EventScope{TurnID: "turn", Source: "runtime_tool"},
		Tool: &session.EventTool{ID: id, Name: "fixture__search", Status: "pending", Binding: &tool.Binding{Name: "fixture__search", Identity: "test", Version: "1"},
			Execution: tool.InvocationContext{SessionID: ref.SessionID, TurnID: "turn", ItemID: id}, Parent: &session.EventParentTool{Kind: "code_mode", CallID: "script", Name: "js_exec"}}}
}

func TestAdmissionIndexRevalidatesOtherWriterAndIsolatesResults(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%t", oversized), func(t *testing.T) {
			store, active := newEventPageIndexFixture(t, 64)
			if oversized {
				store.eventLogCacheMaxBytes = 128
			}
			ref := active.SessionRef
			if _, err := store.AppendEvent(t.Context(), session.AppendEventRequest{SessionRef: ref, Event: testBoundCall(ref, "a")}); err != nil {
				t.Fatal(err)
			}
			if !oversized {
				if _, _, err := store.PendingToolCalls(t.Context(), ref); err != nil {
					t.Fatal(err)
				}
			}
			prior, err := store.DispatchHistory(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			got := prior.Bindings()
			if len(got) != 1 || got["fixture__search"].Version != "1" {
				t.Fatalf("binding history=%d", len(got))
			}
			delete(got, "fixture__search")

			peer := newLogicalTestStore(t, Config{RootDir: store.rootDir})
			b := testBoundCall(ref, "b")
			b.Tool.Binding.Version = "2"
			if _, err := peer.AppendEvent(t.Context(), session.AppendEventRequest{SessionRef: ref, Event: b}); err != nil {
				t.Fatal(err)
			}
			reads := 0
			store.eventLogLineRead = func(string, int, int64) { reads++ }
			for range 3 {
				history, err := session.ReadDispatchHistory(t.Context(), store, ref)
				if err != nil {
					t.Fatal(err)
				}
				receipt, err := store.EventReceipt(t.Context(), ref, "b")
				if err != nil || receipt == nil || receipt.Tool.Binding.Version != "2" {
					t.Fatalf("stale receipt: %v", err)
				}
				receipt.Tool.Binding.Version = "modified"
				before, known := history.BindingBefore(b.Tool.Name, b.Tool.Execution)
				if !known || before.Version != "1" || history.Bindings()[b.Tool.Name].Version != "2" {
					t.Fatal("stale or mutable dispatch history")
				}
			}
			if reads != 1 {
				t.Fatalf("read %d event lines for one peer append", reads)
			}
			foreign := ref
			foreign.UserID = "other"
			if _, err := store.DispatchHistory(t.Context(), foreign); !errors.Is(err, session.ErrSessionNotFound) {
				t.Fatalf("identity mismatch: %v", err)
			}
			rev, pending, err := store.PendingToolCalls(t.Context(), ref)
			if err != nil || len(pending) != 2 {
				t.Fatalf("pending=%d err=%v", len(pending), err)
			}
			pending[0].Tool.Binding.Name = "mutated"
			original, err := peer.Session(t.Context(), ref)
			if err != nil || original.Revision != rev {
				t.Fatal("pending calls read the wrong revision", err)
			}
			_, again, err := store.PendingToolCalls(t.Context(), ref)
			if err != nil || again[0].Tool.Binding.Name != "fixture__search" {
				t.Fatal("pending call mutated cache", err)
			}
		})
	}
}

func TestSessionPhaseDiagnosticsRedactPayload(t *testing.T) {
	var buf bytes.Buffer
	store := NewStore(Config{RootDir: t.TempDir(), Diagnostics: slog.New(slog.NewJSONHandler(&buf, nil))})
	active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "test", UserID: "test", PreferredSessionID: "private-session"})
	if err != nil {
		t.Fatal(err)
	}
	store.transactionFault = func(phase string) error {
		if phase == "after_commit" {
			return fmt.Errorf("private cause: %w", context.DeadlineExceeded)
		}
		return nil
	}
	_, err = store.AppendEvent(t.Context(), session.AppendEventRequest{SessionRef: active.SessionRef, Event: session.NewModelInvocationReceipt(model.Invocation{ID: "private-attempt", Provider: "private-provider", Model: "private-model"}, "chat")})
	if !session.IsCommitted(err) {
		t.Fatalf("wanted committed failure: %v", err)
	}
	log := buf.String()
	if !strings.Contains(log, "wal_apply") || !strings.Contains(log, "append_model_receipt") || !strings.Contains(log, "deadline") || !strings.Contains(log, "elapsed_ms") || !strings.Contains(log, "\"committed\":true") || strings.Contains(log, "private") || strings.Contains(log, store.rootDir) {
		t.Fatalf("unsafe or missing phases: %s", log)
	}
}

// Compare full and projected admission reads on the same warm journal.
func BenchmarkLongSessionAdmission(b *testing.B) {
	store, active := newEventPageIndexFixture(b, 0)
	ref := active.SessionRef
	payload := strings.Repeat("x", 5100)
	for batch := range 13 {
		events := make([]*session.Event, 512)
		for i := range events {
			id := fmt.Sprintf("history-%d-%d", batch, i)
			events[i] = &session.Event{ID: id, Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "observation"}, Meta: map[string]any{"output": payload}}
		}
		if _, err := store.AppendEvents(b.Context(), session.AppendEventsRequest{SessionRef: ref, Events: events}); err != nil {
			b.Fatal(err)
		}
	}
	call := testBoundCall(ref, "nested")
	if _, err := store.AppendEvents(b.Context(), session.AppendEventsRequest{SessionRef: ref, Events: []*session.Event{call, testBoundResult(call)}}); err != nil {
		b.Fatal(err)
	}
	if _, _, err := store.PendingToolCalls(b.Context(), ref); err != nil {
		b.Fatal(err)
	}
	for _, operation := range []string{"repair_full", "repair_projected", "binding_full", "binding_projected"} {
		b.Run(operation, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var err error
				switch operation {
				case "repair_full", "binding_full":
					var loaded session.LoadedSession
					loaded, err = store.LoadSession(b.Context(), session.LoadSessionRequest{SessionRef: ref, IncludeTransient: true})
					if err == nil && operation == "repair_full" {
						_, err = session.PairToolFacts(loaded.Events)
					}
				case "repair_projected":
					_, _, err = store.PendingToolCalls(b.Context(), ref)
				case "binding_projected":
					var h session.DispatchHistory
					h, err = store.DispatchHistory(b.Context(), ref)
					if err == nil && len(h.Bindings()) != 1 {
						b.Fatal("missing binding")
					}
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func testBoundResult(call *session.Event) *session.Event {
	result := session.CloneEvent(call)
	result.ID += "-result"
	result.Type = session.EventTypeToolResult
	result.Tool.Outcome = session.ToolOutcomeSucceeded
	result.Tool.Status = "completed"
	result.Tool.Result = &tool.Result{Content: []tool.ContentBlock{tool.Text("ok")}}
	return result
}

func TestAdmissionIndexCrossesDecodedBudgetWithoutRescan(t *testing.T) {
	store, active := newEventPageIndexFixture(t, 8)
	ref := active.SessionRef
	path := store.newDocumentPath(active)
	if _, err := store.Events(t.Context(), session.EventsRequest{SessionRef: ref}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(eventLogPath(path))
	if err != nil {
		t.Fatal(err)
	}
	store.eventLogCacheMaxBytes = info.Size() + 1
	if store.decodedLog(path) == nil {
		t.Fatal("fixture did not warm the decoded cache")
	}
	reads := 0
	store.eventLogLineRead = func(string, int, int64) { reads++ }
	for turn := 8; turn < 11; turn++ {
		appendLifecycleEvents(t, store, ref, turn, 1)
		if _, pending, err := store.PendingToolCalls(t.Context(), ref); err != nil || len(pending) != 0 {
			t.Fatalf("pending: %v %v", pending, err)
		}
		cut, err := store.LoadInvocationSession(t.Context(), ref)
		if err != nil || len(cut.Events) != turn+1 {
			t.Fatalf("got %d events, want %d: %v", len(cut.Events), turn+1, err)
		}
		old, err := store.EventReceipt(t.Context(), ref, "event-0001")
		if err != nil || old == nil || old.Seq != 1 {
			t.Fatalf("lost receipt: %v", err)
		}
		if reads != turn+1-8 {
			t.Fatalf("read %d lines for %d appends after crossing cache limit", reads, turn+1-8)
		}
	}
	if store.decodedLog(path) != nil {
		t.Fatal("oversized decoded cache retained")
	}
}

func TestAdmissionIndexConcurrentPrewarmAndAppend(t *testing.T) {
	store, active := newEventPageIndexFixture(t, 4)
	store.eventLogCacheMaxBytes = 1
	ref, path := active.SessionRef, store.newDocumentPath(active)
	var writers sync.WaitGroup
	for n := range 4 {
		writers.Go(func() {
			for i := range 8 {
				if _, err := store.prewarmIndex(t.Context(), path); err != nil {
					t.Error(err)
					return
				}
				call := testBoundCall(ref, fmt.Sprintf("concurrent-%d-%d", n, i))
				if _, err := store.AppendEvents(t.Context(), session.AppendEventsRequest{SessionRef: ref, Events: []*session.Event{call, testBoundResult(call)}}); err != nil {
					t.Error(err)
					return
				}
				receipt, err := store.EventReceipt(t.Context(), ref, call.ID)
				if err != nil || receipt == nil || receipt.ID != call.ID {
					t.Errorf("missing receipt %s: %v", call.ID, err)
					return
				}
			}
		})
	}
	writers.Wait()
	if _, pending, err := store.PendingToolCalls(t.Context(), ref); err != nil || len(pending) != 0 {
		t.Fatalf("pending: %v %v", pending, err)
	}
	all, err := store.Events(t.Context(), session.EventsRequest{SessionRef: ref, IncludeTransient: true})
	if err != nil || len(all) != 68 {
		t.Fatalf("stored %d events: %v", len(all), err)
	}
}

func TestAdmissionIndexRejectsAmbiguousRepair(t *testing.T) {
	call := testBoundCall(session.SessionRef{SessionID: "fixture"}, "child")
	outcome := testBoundResult(call)
	conflict := session.CloneEvent(outcome)
	conflict.Tool.Name = "wrong"
	legacy := session.CloneEvent(outcome)
	legacy.Tool.Execution = tool.InvocationContext{}
	for name, events := range map[string][]*session.Event{
		"pending": {call}, "legacy": {call, legacy}, "conflict": {call, conflict},
		"duplicate": {call, outcome, outcome}, "reused": {call, outcome, call, outcome},
	} {
		t.Run(name, func(t *testing.T) {
			var index turnIndex
			for _, e := range events {
				index.add(e, eventAppendRecord{length: 4096})
			}
			if index.tools.complete() {
				t.Fatal("inconclusive facts bypassed full pairing")
			}
			if name == "pending" && index.bytes() < 4096 {
				t.Fatal("pending event payload not charged")
			}
		})
	}
}

func TestAdmissionIndexApprovalsAtDurableCut(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%t", disk), func(t *testing.T) {
			files, active := newEventPageIndexFixture(t, 1)
			ctx, ref := t.Context(), active.SessionRef
			if disk {
				files.eventLogCacheMaxBytes = 1
			}
			peer := newLogicalTestStore(t, Config{RootDir: files.rootDir})
			add := func(event *session.Event) {
				t.Helper()
				if _, err := peer.AppendEvent(ctx, session.AppendEventRequest{SessionRef: ref, Event: event}); err != nil {
					t.Fatal(err)
				}
			}
			approval := &session.ApprovalRecord{Schema: session.ApprovalSchemaVersion, SessionID: active.SessionID, RequestID: "decision", RunID: "run", TurnID: "turn", ToolCallID: "call", ToolName: "Read", Status: session.ApprovalRecordPending, Revision: 1, Input: []byte("\"" + strings.Repeat("x", 65536) + "\"")}
			event := &session.Event{ID: "pending", Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Approval: approval}
			add(event)
			version := func(want uint64) {
				t.Helper()
				got, err := session.ReadApprovalEvent(ctx, files, ref, approval.RequestID)
				if err != nil || got == nil || got.Approval.Revision != want || len(got.Approval.Input) != 65538 || got.Approval.Input[1] != 'x' {
					t.Fatalf("approval lookup at revision %d failed: %v", want, err)
				}
				got.Approval.Input[1] = 'y'
			}
			version(1)
			version(1)
			event.ID, approval.Revision, approval.Status = "settled", 2, session.ApprovalRecordResolved
			add(event)
			version(2)
			version(2)
			if missing, err := session.ReadApprovalEvent(ctx, files, ref, "unknown"); err != nil || missing != nil {
				t.Fatal("invented approval", err)
			}
			err := files.withAdmissionIndex(ctx, ref, func(_ persistedDocument, _ string, idx *eventAppendIndex, _ []*session.Event) error {
				if idx.dispatch.Bytes() >= 1024 {
					t.Error("approval input retained in admission index")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAdmissionIndexConsentSnapshotAndRevocation(t *testing.T) {
	active := session.Session{SessionRef: session.SessionRef{SessionID: "worker"}, CWD: "workspace", CreatedAt: time.Unix(10, 0)}
	scope := session.AuthorizationScope{Authority: "host", Workspace: active.CWD, SessionID: active.SessionID, SessionIncarnation: active.CreatedAt.UTC().Format(time.RFC3339Nano), SourceID: "test", SourceRevision: "v1", PolicyRevision: "1", Tool: "docs"}
	grant := &session.ApprovalRecord{RequestID: "consent", Revision: 2, Approved: true, Status: session.ApprovalRecordResolved, Outcome: "selected", OptionID: "allow",
		Authorization: &session.ApprovalAuthorization{Schema: session.AuthorizationSchemaVersion, Scope: scope, CallDigest: "call", Choices: []session.AuthorizationChoice{{OptionID: "allow", Persistence: session.AuthorizationSession}}},
		Approval:      &session.ProtocolApproval{Options: []session.ProtocolApprovalOption{{ID: "allow", Kind: "allow_once"}}}}
	var index session.DispatchIndex
	index.Append(&session.Event{ID: "accepted", Seq: 1, Approval: grant})
	prior := index.Snapshot()
	index.Append(&session.Event{ID: "late", Seq: 2, Approval: &session.ApprovalRecord{RequestID: "consent", Revision: 1}})
	if len(index.Authorizations(active).Consents) != 1 || index.ApprovalEventID("consent") != "accepted" {
		t.Fatal("late lower revision replaced consent")
	}
	index.Append(&session.Event{ID: "revoke", Seq: 3, AuthorizationRevocation: &session.AuthorizationRevocation{Schema: session.AuthorizationSchemaVersion, Scope: scope}})
	current := index.Authorizations(active)
	if len(current.Consents) != 0 || current.Revocations[scope.Key()] != 3 || len(prior.Authorizations(active).Consents) != 1 {
		t.Fatal("revocation lost or mutated prior snapshot")
	}
	grant.RequestID, grant.Authorization.Revocation = "renew", 3
	index.Append(&session.Event{ID: "renewed", Seq: 4, Approval: grant})
	if len(index.Authorizations(active).Consents) != 1 {
		t.Fatal("renewed consent missing")
	}
	active.CreatedAt = active.CreatedAt.Add(time.Second)
	if got := index.Authorizations(active); len(got.Consents) != 0 || len(got.Revocations) != 0 {
		t.Fatal("consent crossed session incarnation")
	}
}

func TestAdmissionIndexFollowsReplayWithoutSecondLogPass(t *testing.T) {
	writer, active := newEventPageIndexFixture(t, 46)
	store := newLogicalTestStore(t, Config{RootDir: writer.rootDir})
	store.eventLogCacheMaxBytes = 128
	ref := active.SessionRef
	var replay, extra int
	store.eventPageLineRead = func(string, int, int64) { replay++ }
	store.eventLogLineRead = func(string, int, int64) { extra++ }
	req := session.EventPageRequest{SessionRef: ref, Visibility: session.EventPageClientReplay, Limit: 11}
	drain := func() {
		t.Helper()
		for {
			page, err := store.EventsPage(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if page.HasMore && page.NextSeq <= req.AfterSeq {
				t.Fatal("replay did not advance")
			}
			req.AfterSeq = page.NextSeq
			if !page.HasMore {
				return
			}
		}
	}
	drain()
	if replay != 50 || req.AfterSeq != 46 {
		t.Fatalf("replay read=%d cursor=%d", replay, req.AfterSeq)
	}
	if _, err := store.DispatchHistory(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	if extra != 0 {
		t.Fatalf("admission decoded %d already replayed records", extra)
	}
	call := testBoundCall(ref, "incoming")
	if _, err := writer.AppendEvents(t.Context(), session.AppendEventsRequest{SessionRef: ref, Events: []*session.Event{
		{ID: "journal", Type: session.EventTypeLifecycle, Visibility: session.VisibilityJournal, Lifecycle: &session.EventLifecycle{Status: "observation"}}, call,
	}}); err != nil {
		t.Fatal(err)
	}
	drain()
	h, err := store.DispatchHistory(t.Context(), ref)
	if err != nil || h.Bindings()["fixture__search"].Version != "1" || extra != 0 {
		t.Fatalf("peer tail: extra=%d err=%v", extra, err)
	}
	for _, id := range []string{"event-0001", "journal", "incoming"} {
		e, err := store.EventReceipt(t.Context(), ref, id)
		if err != nil || e == nil || e.ID != id {
			t.Fatalf("receipt for %s: %v", id, err)
		}
	}
}

func TestAdmissionIndexRejectsRewrittenReplayPrefix(t *testing.T) {
	writer, active := newEventPageIndexFixture(t, 24)
	store := newLogicalTestStore(t, Config{RootDir: writer.rootDir})
	store.eventLogCacheMaxBytes = 128
	ref := active.SessionRef
	page, err := store.EventsPage(t.Context(), session.EventPageRequest{SessionRef: ref, Visibility: session.EventPageClientReplay, Limit: 7})
	if err != nil || !page.HasMore {
		t.Fatalf("partial replay: %v", err)
	}
	doc, err := store.resolveWritePath(active)
	if err != nil {
		t.Fatal(err)
	}
	path := eventLogPath(doc)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Preserve file identity, physical size and the page's last record.
	// The change lies before the anchor and still invalidates the partial index.
	data = bytes.ReplaceAll(data, []byte("event-0001"), []byte("event-9999"))
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-time.Hour)
	if err = os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	if old, err := store.EventReceipt(t.Context(), ref, "event-0001"); err != nil || old != nil {
		t.Fatalf("stale identity survived rewrite: %v %v", old, err)
	}
	if next, err := store.EventReceipt(t.Context(), ref, "event-9999"); err != nil || next == nil || next.ID != "event-9999" {
		t.Fatalf("missing rewritten identity: %v %v", next, err)
	}
}
