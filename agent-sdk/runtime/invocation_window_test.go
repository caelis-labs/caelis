package runtime

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

func TestInvocationWindowMatchesFullProjection(t *testing.T) {
	ctx := t.Context()
	cfg := sessionfile.Config{RootDir: t.TempDir()}
	files := sessionfile.NewStore(cfg)
	active, err := files.StartSession(ctx, session.StartSessionRequest{AppName: "test", UserID: "user"})
	if err != nil {
		t.Fatal(err)
	}
	ref := active.SessionRef
	input := func(id string) *session.Event {
		m := model.NewTextMessage(model.RoleUser, id)
		return &session.Event{ID: id, Type: session.EventTypeUser, Message: &m}
	}
	summary := func(id string, cut *session.Event, retain ...string) *session.Event {
		return &session.Event{ID: id, Type: session.EventTypeCompact, Text: asyncFixtureSummary, Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{ContractVersion: 1, SummarizedThroughSeq: cut.Seq, SummarizedThroughID: cut.ID, RetainedInputIDs: retain})}}
	}
	appendPeer := func(events ...*session.Event) []*session.Event {
		t.Helper()
		out, err := sessionfile.NewStore(cfg).AppendEvents(ctx, session.AppendEventsRequest{SessionRef: ref, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	check := func(wantFull bool) {
		t.Helper()
		all, err := files.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref})
		if err != nil {
			t.Fatal(err)
		}
		main := mainInvocationEvents(all.Events)
		want := compact.PromptEventsFromLatestCompact(main)
		for _, reader := range []*sessionfile.Store{files, sessionfile.NewStore(cfg)} {
			cut, err := reader.LoadInvocationSession(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			got := compact.PromptEventsFromLatestCompact(mainInvocationEvents(cut.Events))
			if !reflect.DeepEqual(got, want) || cut.Session.Revision != all.Session.Revision || !reflect.DeepEqual(cut.State, all.State) {
				t.Fatalf("indexed request diverged from full projection at revision %d (%d vs %d events)", all.Session.Revision, len(got), len(want))
			}
			if wantFull != (len(main) == len(cut.Events)) {
				t.Fatalf("full prefix required=%t; read %d of %d events", wantFull, len(cut.Events), len(main))
			}
			_, tracker := requestmeta.WithTracker(ctx, cut.Events, cut.Prefix)
			expected := main
			for _, tail := range []*session.Event{nil, input("new"), input("another")} {
				if tail != nil {
					tail.Seq = session.LastEventSeq(expected) + 1
					expected = append(expected, tail)
					tracker.Append(tail)
				}
				got, err := tracker.PrefixHash()
				want, hashErr := requestmeta.Fingerprint(expected)
				if err != nil || hashErr != nil || got != want {
					t.Fatalf("inexact prefix at revision %d through %d: %s != %s (%v, %v)", cut.Session.Revision, session.LastEventSeq(expected), got, want, err, hashErr)
				}
			}
			cut.Events[0].ID = "mutated"
			next, err := reader.LoadInvocationSession(ctx, ref)
			if err != nil || next.Events[0].ID == "mutated" {
				t.Fatal("borrowed cached event", err)
			}
		}
	}
	appendPeer(historyToolStep(active.SessionID, 1, mcp.BindingForDefinition(fixtureMCPDefinition("fixture")), "")...)
	events := appendPeer(input("one"), input("two"), input("three"), input("after-cut"))
	check(true)
	appendPeer(summary("cut", events[2], "three", "one"), input("after-checkpoint"))
	check(false)
	// Older asynchronous results must not move the cut backwards.
	appendPeer(summary("stale", events[1]), input("tail"))
	check(false)
	proto := session.NewAgentCommunicationProtocol(session.ProtocolAgentCommunication{Text: "unread"})
	proto.Update.MessageID = "mail"
	msg := model.NewTextMessage(model.RoleUser, "unread"+session.AgentCommunicationPromptFooter(session.ParentCommunicationActor()))
	mail := appendPeer(&session.Event{ID: "mail", Type: session.EventTypeContext, Text: "unread", Actor: session.ParentCommunicationActor(), Protocol: &proto, Message: &msg})[0]
	check(false)
	appendPeer(summary("retain-mail", mail, "mail"))
	check(false)
	appendPeer(summary("covered-mail", mail))
	check(false)
}

type countingInvocationStore struct {
	*asyncFaultStore
	reads atomic.Int32
}

func (s *countingInvocationStore) LoadSession(ctx context.Context, req session.LoadSessionRequest) (session.LoadedSession, error) {
	s.reads.Add(1)
	return s.Store.LoadSession(ctx, req)
}

func TestInvocationWindowBelowCompactionThreshold(t *testing.T) {
	for _, mode := range []string{"static", "async"} {
		t.Run(mode, func(t *testing.T) {
			h := newAsyncHarness(t, "")
			last := h.load(t).Events[0]
			cut := &session.Event{ID: "checkpoint", Type: session.EventTypeCompact, Text: asyncFixtureSummary, Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{ContractVersion: 1, SummarizedThroughID: last.ID, SummarizedThroughSeq: last.Seq})}}
			if _, err := h.store.AppendEvent(h.ctx, session.AppendEventRequest{SessionRef: h.active.SessionRef, MutationGuard: session.RuntimeMutationGuard(h.ctx), Event: cut}); err != nil {
				t.Fatal(err)
			}
			store := &countingInvocationStore{asyncFaultStore: h.store}
			h.rt.sessions = store
			h.rt.compaction.Async.StartRatio = .8
			var run agent.RunResult
			if mode == "static" {
				h.rt.compaction.Async.Enabled = false
				var err error
				run, err = h.rt.Run(h.ctx, agent.RunRequest{SessionRef: h.active.SessionRef, Input: "answer", AgentSpec: agent.AgentSpec{Model: h.llm}})
				if err != nil {
					t.Fatal(err)
				}
				defer run.Handle.Close()
			} else {
				run = h.run(t)
			}
			req := receiveSnapshotValue(t, h.llm.foreground)
			if mode == "async" && req.request.Source == nil {
				t.Fatal("missing sampling proof")
			}
			h.llm.responses <- asyncTextResponse("done", 220)
			if err := run.Handle.WaitCompletion(h.ctx); err != nil {
				t.Fatal(err)
			}
			if n := store.reads.Load(); n != 0 {
				t.Fatalf("%d full Session reads below watermark", n)
			}
		})
	}
}
