package runtime

import (
	"context"
	"errors"
	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestActiveInputBatchPersistenceFailureAndRoundTrip(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"kernel", "controller"} {
		for _, fail := range []bool{false, true} {
			t.Run(path+map[bool]string{false: "/roundtrip", true: "/second-input-failure"}[fail], func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				root := t.TempDir()
				store := &invalidSecondInputStore{Store: newLogicalFileStore(t, sessionfile.Config{RootDir: root, Attachments: true}), fail: fail}
				active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "active-batch-test"})
				if err != nil {
					t.Fatal(err)
				}
				if path == "controller" {
					active, err = store.BindController(ctx, session.BindControllerRequest{SessionRef: active.SessionRef,
						Binding: session.ControllerBinding{Kind: session.ControllerKindACP, ControllerID: "remote", EpochID: "epoch", RemoteSessionID: "remote-session"}})
					if err != nil {
						t.Fatal(err)
					}
				}
				fence, err := store.AcquireSessionFence(ctx, session.AcquireSessionFenceRequest{SessionRef: active.SessionRef, OwnerID: "test-host"})
				if err != nil {
					t.Fatal(err)
				}
				ctx = session.ContextWithRuntimeFence(ctx, fence)
				defer func() {
					if err := store.ReleaseSessionFence(context.WithoutCancel(ctx), session.SessionFenceReleaseRequest(fence)); err != nil {
						t.Errorf("release test fence: %v", err)
					}
				}()
				inputs := []agent.AgentCommunicationInput{
					{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "one", Name: "one"}, Input: "first report", DisplayInput: "First report", MessageID: "mail-one"},
					{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "two", Name: "two"}, Input: "second report", DisplayInput: "Second report", MessageID: "mail-two"},
				}
				probe := &steerRuntimeModel{started: make(chan struct{}), releaseFirst: make(chan struct{})}
				remoteHandle := newTestControllerTurnHandle(nil)
				remoteStarted := make(chan struct{})
				var remoteParts, remoteInitialParts []model.ContentPart
				var remoteTurn string
				remoteCalls := 0
				backend := steeringACPController{
					stubACPController: stubACPController{runTurn: func(_ context.Context, req controller.TurnRequest) (controller.TurnHandle, error) {
						remoteTurn, remoteInitialParts = req.TurnID, req.ContentParts
						close(remoteStarted)
						return remoteHandle, nil
					}},
					steerController: func(_ context.Context, req controller.ControllerSteerRequest) error {
						remoteCalls++
						if req.TurnID != remoteTurn {
							t.Errorf("steering changed Turn")
						}
						remoteParts = req.ContentParts
						return req.Commit()
					},
				}
				rt, err := New(testConfigWithACPForwarder(Config{Sessions: store, AgentFactory: chat.Factory{}, Controllers: backend}))
				if err != nil {
					t.Fatal(err)
				}
				capture := &testSourceCapture{}
				var initialParts []model.ContentPart
				if path == "controller" {
					initialParts = []model.ContentPart{
						{Type: model.ContentPartText, Text: "initial"},
						{Type: model.ContentPartImage, MimeType: "image/png", FileName: "input", Data: "aGk="},
					}
				}
				result, err := rt.Run(ctx, agent.RunRequest{SessionRef: active.SessionRef, Input: "initial", InputOperationID: "initial-id", ContentParts: initialParts, SourceObserver: capture, AgentSpec: agent.AgentSpec{Name: "chat", Model: probe}})
				if err != nil {
					t.Fatal(err)
				}
				started := probe.started
				if path == "controller" {
					started = remoteStarted
				}
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("initial Turn did not start")
				}
				if path == "controller" && !reflect.DeepEqual(remoteInitialParts, initialParts) {
					t.Fatal("ACP controller lost the committed user image")
				}
				err = result.Handle.Submit(agent.Submission{Kind: agent.SubmissionKindAgentCommunication, Inputs: inputs})
				if path == "kernel" {
					if err != nil {
						t.Fatal(err)
					}
					close(probe.releaseFirst)
					err = result.Handle.WaitCompletion(ctx)
				} else {
					remoteHandle.finish()
					if waitErr := result.Handle.WaitCompletion(ctx); waitErr != nil {
						t.Fatal(waitErr)
					}
				}
				if (err != nil) != fail {
					t.Fatalf("error = %v, want failure %v", err, fail)
				}
				loaded, err := newLogicalFileStore(t, sessionfile.Config{RootDir: root}).LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
				if err != nil {
					t.Fatal(err)
				}
				var initial *session.Event
				for _, event := range loaded.Events {
					if event.Meta["input_operation_id"] == nil {
						continue
					}
					if initial != nil || event.Type != session.EventTypeUser || event.Meta["input_operation_id"] != "initial-id" {
						t.Fatalf("misattributed input: %+v", event)
					}
					initial = event
				}
				if initial == nil {
					t.Fatal("reopen lost initial operation")
				}
				events := contextEvents(loaded.Events)
				if fail {
					if len(events) != 0 || len(contextEvents(capture.Events())) != 0 {
						t.Fatal("partial batch was persisted or published")
					}
					if path == "kernel" && len(probe.Requests()) != 1 {
						t.Fatal("failed batch reached model")
					}
					return
				}
				if len(events) != 2 {
					t.Fatalf("input events = %d", len(events))
				}
				var rebuilt []model.Message
				var parts []model.ContentPart
				for i, event := range events {
					if !reflect.DeepEqual(event.Actor, inputs[i].Source) || event.Scope.TurnID != events[0].Scope.TurnID {
						t.Fatalf("source/Turn changed: %#v", event)
					}
					if session.EventMessageID(event) != inputs[i].MessageID {
						t.Fatalf("reopened correlation = %q, want %q", session.EventMessageID(event), inputs[i].MessageID)
					}
					message, _ := session.ModelMessageOf(event)
					projected, _ := chat.InputMessage(runtimeinput.WithManagedProvenance(ctx), event)
					rebuilt = append(rebuilt, projected)
					parts = append(parts, model.ContentPartsFromParts(message.Parts)...)
				}
				if path == "kernel" {
					requests := probe.Requests()
					if len(requests) != 2 {
						t.Fatalf("model calls = %d", len(requests))
					}
					messages := userMessages(requests[1].Messages)
					original, _ := chat.InputMessage(runtimeinput.WithManagedProvenance(ctx), initial)
					if len(messages) != 3 || !reflect.DeepEqual(messages[0], original) || !reflect.DeepEqual(messages[1:], rebuilt) {
						t.Fatal("reopened context differs from live model input")
					}
				} else if remoteCalls != 1 || !reflect.DeepEqual(parts, remoteParts) {
					t.Fatal("batch did not use one canonical controller steering request")
				}
			})
		}
	}
}

// Fail validation of the second input inside the real Store. Individual
// appends would have committed the first input before discovering this fault.
type invalidSecondInputStore struct {
	*sessionfile.Store
	fail   bool
	inputs int
}

func (s *invalidSecondInputStore) prepare(event *session.Event) *session.Event {
	event = session.CloneEvent(event)
	if session.EventTypeOf(event) == session.EventTypeContext {
		s.inputs++
		if s.fail && s.inputs == 2 {
			return nil
		}
	}
	return event
}

func (s *invalidSecondInputStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	req.Event = s.prepare(req.Event)
	return s.Store.AppendEvent(ctx, req)
}

func (s *invalidSecondInputStore) AppendEvents(ctx context.Context, req session.AppendEventsRequest) ([]*session.Event, error) {
	req.Events = session.CloneEvents(req.Events)
	for i := range req.Events {
		req.Events[i] = s.prepare(req.Events[i])
	}
	return s.Store.AppendEvents(ctx, req)
}

func TestInputBatchPersistenceFailureAndRoundTrip(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"kernel", "controller"} {
		for _, fail := range []bool{false, true} {
			name := "roundtrip"
			if fail {
				name = "second-input-failure"
			}
			t.Run(path+"/"+name, func(t *testing.T) {
				root := t.TempDir()
				store := &invalidSecondInputStore{Store: newLogicalFileStore(t, sessionfile.Config{RootDir: root}), fail: fail}
				active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "caelis", UserID: "batch-test"})
				if err != nil {
					t.Fatal(err)
				}
				if path == "controller" {
					active, err = store.BindController(t.Context(), session.BindControllerRequest{
						SessionRef: active.SessionRef,
						Binding:    session.ControllerBinding{Kind: session.ControllerKindACP, ControllerID: "remote", EpochID: "epoch"},
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				inputs := []agent.AgentCommunicationInput{
					{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "first", Name: "first"}, Input: "first input", MessageID: "mail-first"},
					{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "second", Name: "second"}, Input: "second input", MessageID: "mail-second"},
				}
				probe := &durableIdentityModel{text: "ack"}
				remoteCalls := 0
				var remoteParts []model.ContentPart
				rt, err := New(testConfigWithACPForwarder(Config{
					Sessions: store, AgentFactory: chat.Factory{},
					Controllers: stubACPController{runTurn: func(_ context.Context, req controller.TurnRequest) (controller.TurnHandle, error) {
						remoteCalls++
						remoteParts = req.ContentParts
						handle := newTestControllerTurnHandle(nil)
						handle.finish()
						return handle, nil
					}},
				}))
				if err != nil {
					t.Fatal(err)
				}
				var result agent.RunResult
				result, err = rt.Run(t.Context(), agent.RunRequest{
					SessionRef: active.SessionRef, InputKind: agent.SubmissionKindAgentCommunication, Inputs: inputs,
					AgentSpec: agent.AgentSpec{Name: "chat", Model: probe},
				})
				if err == nil {
					_, err = drainRunnerEvents(t, result.Handle)
				}
				if (err != nil) != fail {
					t.Fatalf("error = %v, want failure %v", err, fail)
				}
				reopened := newLogicalFileStore(t, sessionfile.Config{RootDir: root})
				loaded, loadErr := reopened.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				events := contextEvents(loaded.Events)
				if fail {
					if len(events) != 0 {
						t.Fatalf("partial input survived reopen: %#v", events)
					}
					if remoteCalls != 0 || len(probe.messages) != 0 {
						t.Fatal("failed batch reached model/controller")
					}
					return
				}
				if len(events) != 2 {
					t.Fatalf("reopened input count = %d", len(events))
				}
				var rebuilt []model.Message
				var rebuiltParts []model.ContentPart
				for i, event := range events {
					message, ok := session.ModelMessageOf(event)
					if !ok {
						t.Fatal("missing canonical model message")
					}
					if !reflect.DeepEqual(event.Actor, inputs[i].Source) {
						t.Fatalf("source %d changed: %#v", i, event.Actor)
					}
					if session.EventMessageID(event) != inputs[i].MessageID {
						t.Fatalf("reopened correlation %d = %q, want %q", i, session.EventMessageID(event), inputs[i].MessageID)
					}
					rebuilt = append(rebuilt, message)
					rebuiltParts = append(rebuiltParts, model.ContentPartsFromParts(message.Parts)...)
				}
				want := []model.Message{
					model.NewTextMessage(model.RoleUser, "first input\n\nFrom: first"),
					model.NewTextMessage(model.RoleUser, "second input\n\nFrom: second"),
				}
				if !reflect.DeepEqual(rebuilt, want) {
					t.Fatalf("rebuilt context = %#v, want %#v", rebuilt, want)
				}
				if path == "kernel" && !reflect.DeepEqual(rebuilt, userMessages(probe.messages)) {
					t.Fatal("reopened context differs from model input")
				}
				if path == "controller" && (remoteCalls != 1 || !reflect.DeepEqual(rebuiltParts, remoteParts)) {
					t.Fatal("reopened context differs from controller input")
				}
			})
		}
	}
}

func TestInputBatchPersistenceRequiresExactFence(t *testing.T) {
	t.Parallel()
	store := newLogicalFileStore(t, sessionfile.Config{RootDir: t.TempDir()})
	active, err := store.StartSession(t.Context(), session.StartSessionRequest{AppName: "caelis", UserID: "batch-test"})
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := buildRunInputEvents(active, "turn", agent.RunRequest{
		InputKind: agent.SubmissionKindAgentCommunication,
		Inputs: []agent.AgentCommunicationInput{
			{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "a"}, Input: "one"},
			{Source: session.ActorRef{Kind: session.ActorKindParticipant, ID: "b"}, Input: "two"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fence, err := store.AcquireSessionFence(t.Context(), session.AcquireSessionFenceRequest{SessionRef: active.SessionRef, OwnerID: "host"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := session.ContextWithRuntimeFence(t.Context(), fence)
	if err = store.ReleaseSessionFence(t.Context(), session.SessionFenceReleaseRequest(fence)); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{sessions: store}
	if _, err = rt.appendInputEvents(ctx, active.SessionRef, inputs); !errors.Is(err, session.ErrFenceConflict) {
		t.Fatalf("stale fence error = %v", err)
	}
	loaded, err := store.LoadSession(t.Context(), session.LoadSessionRequest{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	if len(contextEvents(loaded.Events)) != 0 {
		t.Fatal("rejected input was persisted through fallback")
	}
}

// The embedding's optional correlation identity travels only with Agent
// communication. Ordinary conversation input keeps its existing identity shape,
// an admission without a supplied correlation stays empty, and the correlation
// never becomes the Turn or idempotency identity.
func TestBuildRunInputEventsCarriesSuppliedAgentCorrelationOnly(t *testing.T) {
	t.Parallel()
	active := session.Session{SessionRef: session.SessionRef{SessionID: "correlation"}}
	conversation, err := buildRunInputEvents(active, "turn-conversation", agent.RunRequest{
		InputKind: agent.SubmissionKindConversation, Input: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(conversation) != 1 || session.EventMessageID(conversation[0]) != "" {
		t.Fatalf("conversation identity = %#v, want no correlation", conversation)
	}
	actor := session.ActorRef{Kind: session.ActorKindParticipant, ID: "orbit", Name: "orbit"}
	batch, err := buildRunInputEvents(active, "turn-batch", agent.RunRequest{
		InputOperationID: "not-a-user",
		InputKind:        agent.SubmissionKindAgentCommunication,
		Inputs: []agent.AgentCommunicationInput{
			{Source: actor, Input: "first", MessageID: "mail-1"},
			{Source: actor, Input: "second"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 || session.EventMessageID(batch[0]) != "mail-1" || session.EventMessageID(batch[1]) != "" {
		t.Fatalf("agent correlations = %#v", batch)
	}
	for _, event := range batch {
		if event.Meta["input_operation_id"] != nil || strings.Contains(event.IdempotencyKey, "mail-1") {
			t.Fatalf("correlation leaked into Turn identity: %q", event.IdempotencyKey)
		}
	}
}

func TestTrustedCompletionNoticeSurvivesActiveTurnAndReopen(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := sessionfile.Config{RootDir: t.TempDir()}
	store := newLogicalFileStore(t, cfg)
	active, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "notice"})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatal(err)
	}
	probe := &steerRuntimeModel{started: make(chan struct{}), releaseFirst: make(chan struct{})}
	request := agent.RunRequest{SessionRef: active.SessionRef, Input: "start", AgentSpec: agent.AgentSpec{Name: "chat", Model: probe}}
	run, err := rt.Run(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-probe.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	notice := agent.Submission{
		Kind: runtimeinput.ModelContext, Text: "Participant @reviewer is completed.",
		Actor: session.ActorRef{Kind: session.ActorKindParticipant, ID: "reviewer", Name: "@reviewer"},
	}
	err = run.Handle.(*runner).submitRuntimeModelContext(ctx, notice)
	close(probe.releaseFirst)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Handle.WaitCompletion(ctx); err != nil {
		t.Fatal(err)
	}
	requests := probe.Requests()
	if len(requests) != 2 {
		t.Fatalf("parent made %d model calls", len(requests))
	}
	want := model.NewTextMessage(model.RoleUser, notice.Text)
	if got := userMessages(requests[1].Messages); len(got) != 2 || !reflect.DeepEqual(got[1], want) {
		t.Fatalf("parent did not consume the notice exactly once: %#v", got)
	}
	reopened := newLogicalFileStore(t, cfg)
	loaded, err := reopened.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	events := contextEvents(loaded.Events)
	if len(events) != 1 {
		t.Fatalf("persisted %d context events", len(events))
	}
	e := events[0]
	if e.Actor != notice.Actor || e.Visibility != session.VisibilityCanonical || e.Protocol != nil || session.IsClientReplayEvent(e) {
		t.Fatalf("notice lost its source or became visible: %#v", e)
	}
	resumed, err := New(Config{Sessions: reopened, AgentFactory: chat.Factory{}})
	if err != nil {
		t.Fatal(err)
	}
	next := &durableIdentityModel{text: "done"}
	request.AgentSpec.Model, request.Input = next, "continue"
	run, err = resumed.Run(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Handle.WaitCompletion(ctx); err != nil {
		t.Fatal(err)
	}
	live := userMessages(requests[1].Messages)
	if got := userMessages(next.messages); len(got) != len(live)+1 || !reflect.DeepEqual(got[:len(live)], live) {
		t.Fatalf("reopened model context = %#v, live = %#v", got, live)
	}
}

func TestSteeringInputCorrelationDoesNotAdoptSubmissionIdentity(t *testing.T) {
	t.Parallel()
	metadata := map[string]any{
		"operation_id": "operation-one", "steering_operation_id": "operation-one", "display_input": "display guide",
		"actor": "forged-actor", "message_id": "forged-message", "participant_id": "forged-participant",
		"caelis": map[string]any{"agent_communication": true},
	}
	events, err := buildSteeringInputEvents(session.Session{}, "active-turn", agent.Submission{
		Kind: agent.SubmissionKindConversation, Text: "guide", Metadata: metadata,
	})
	if err != nil || len(events) != 1 {
		t.Fatalf("buildSteeringInputEvents = %#v, %v", events, err)
	}
	event := events[0]
	metadata["operation_id"] = "changed-after-admission"
	if event.Meta["operation_id"] != "operation-one" || event.Meta["steering_operation_id"] != "operation-one" || event.Meta["display_input"] != "display guide" {
		t.Fatalf("canonical steering metadata = %#v", event.Meta)
	}
	if len(event.Meta) != 3 || event.Actor.Kind != session.ActorKindUser || event.MessageID != "" || event.Scope.TurnID != "active-turn" || event.IdempotencyKey != "" {
		t.Fatalf("submission metadata changed canonical ownership: %#v", event)
	}
	for _, invalid := range []any{nil, "", "  ", 42, map[string]any{"id": "operation-one"}} {
		unrelated := &session.Event{Meta: map[string]any{"display_input": "display guide"}}
		preserveSteeringCorrelation(unrelated, map[string]any{"operation_id": invalid, "steering_operation_id": invalid})
		if len(unrelated.Meta) != 1 {
			t.Fatalf("invalid correlation %v was preserved: %#v", invalid, unrelated.Meta)
		}
	}
}

func assertCommittedSteeringCorrelation(t *testing.T, event *session.Event, operation string) {
	t.Helper()
	if event.ID == "" || event.Seq <= 0 || event.Visibility != session.VisibilityCanonical ||
		event.Meta["operation_id"] != operation || event.Meta["steering_operation_id"] != operation {
		t.Fatalf("committed steering lost correlation or persistence evidence: %#v", event)
	}
	if event.ID == operation || session.EventMessageID(event) == operation || session.EventMessageID(event) == "forged-message" {
		t.Fatalf("operation or metadata replaced canonical message/event identity: %#v", event)
	}
	for _, key := range []string{"actor", "message_id", "participant_id", "caelis"} {
		if _, present := event.Meta[key]; present {
			t.Fatalf("canonical steering adopted submission metadata %q: %#v", key, event.Meta)
		}
	}
}

type latePromptStore struct {
	*sessionfile.Store
	commit   bool
	attempts int
}

func (s *latePromptStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	_, err := s.AppendEvents(ctx, session.AppendEventsRequest{SessionRef: req.SessionRef, MutationGuard: req.MutationGuard, Events: []*session.Event{req.Event}})
	return nil, err
}

func (s *latePromptStore) AppendEvents(ctx context.Context, req session.AppendEventsRequest) ([]*session.Event, error) {
	s.attempts++
	if s.commit {
		if _, err := s.Store.AppendEvents(ctx, req); err != nil {
			return nil, err
		}
		return nil, &session.CommittedError{Err: context.DeadlineExceeded}
	}
	return nil, context.DeadlineExceeded
}

func TestPromptAppendConfirmsOnlyExactOriginalBatch(t *testing.T) {
	for _, n := range []int{1, 2} {
		for _, commit := range []bool{true, false} {
			files, active, _ := codeModeStore(t)
			store := &latePromptStore{Store: files, commit: commit}
			rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
			if err != nil {
				t.Fatal(err)
			}
			req := agent.RunRequest{Inputs: []agent.AgentCommunicationInput{{Input: "first"}, {Input: "second"}}[:n]}
			inputs, err := buildRunInputEvents(active, "turn", req)
			if err != nil {
				t.Fatal(err)
			}
			got, err := rt.appendInputEvents(t.Context(), active.SessionRef, inputs)
			if store.attempts != 1 || commit && (err != nil || len(got) != n || got[0].Seq != 1) || !commit && (!errors.Is(err, context.DeadlineExceeded) || len(got) != 0) {
				t.Fatalf("size=%d committed=%v attempts=%d confirmed=%d err=%v", n, commit, store.attempts, len(got), err)
			}
		}
	}
}

// One transport request and one run. The first local write expires
// before publication. The second can lose its acknowledgement as well.
type promptAdmissionStore struct {
	*sessionfile.Store
	attempts int
	lostAck  bool
	guard    session.MutationGuard
}

func (s *promptAdmissionStore) AppendEvent(ctx context.Context, req session.AppendEventRequest) (*session.Event, error) {
	if req.Event.Type != session.EventTypeUser {
		return s.Store.AppendEvent(ctx, req)
	}
	s.attempts++
	if s.attempts == 1 {
		s.guard = req.MutationGuard
		return nil, context.DeadlineExceeded
	}
	if s.attempts != 2 || req.ExpectedRevision == nil || s.guard.FenceID == "" || s.guard != req.MutationGuard || req.Event.IdempotencyKey != "turn-input:stable" {
		return nil, errors.New("unexpected prompt identity, fence or revision")
	}
	event, err := s.Store.AppendEvent(ctx, req)
	if err == nil && s.lostAck {
		return nil, context.DeadlineExceeded
	}
	return event, err
}
func TestPromptAppendRepairsOnlyAbsentFencedInput(t *testing.T) {
	for _, lost := range []bool{false, true} {
		files, active, _ := codeModeStore(t)
		store := &promptAdmissionStore{Store: files, lostAck: lost}
		rt, err := New(Config{Sessions: store, AgentFactory: chat.Factory{}})
		if err != nil {
			t.Fatal(err)
		}
		driver := &mcpScriptModel{steps: func(int, *model.Request) []model.ToolCall { return nil }}
		run, err := rt.Run(t.Context(), agent.RunRequest{SessionRef: active.SessionRef, TurnID: "stable", Input: "one message", AgentSpec: agent.AgentSpec{Model: driver}})
		if err != nil {
			t.Fatal(err)
		}
		if err = run.Handle.WaitCompletion(t.Context()); err != nil {
			t.Fatal(err)
		}
		events, err := files.Events(t.Context(), session.EventsRequest{SessionRef: active.SessionRef})
		if err != nil {
			t.Fatal(err)
		}
		var prompts int
		for _, e := range events {
			if e.Type == session.EventTypeUser {
				prompts++
			}
		}
		if prompts != 1 || store.attempts != 2 || len(driver.requests) != 1 {
			t.Fatalf("lost ack=%v: prompts=%d writes=%d model calls=%d", lost, prompts, store.attempts, len(driver.requests))
		}
	}
}
