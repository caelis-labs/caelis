package inmemory

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestStoreAppendAndListCanonicalEvents(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{
		SessionIDGenerator: func() string { return "sess-1" },
		EventIDGenerator:   func() string { return "evt-1" },
	})
	ctx := context.Background()

	createdSession, err := store.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis",
		UserID:  "user-1",
		Workspace: session.WorkspaceRef{
			Key: "ws-1",
			CWD: "/tmp/ws",
		},
	})

	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}

	_, err = store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: createdSession.SessionRef, Event: &session.Event{
		Message: ptrMessage(model.NewTextMessage(model.RoleAssistant, "hello")),
		Text:    "hello",
	}})

	if err != nil {
		t.Fatalf("AppendEvent() error = %v", err)
	}

	_, err = store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: createdSession.SessionRef, Event: session.MarkNotice(&session.Event{
		Message: ptrMessage(model.NewTextMessage(model.RoleSystem, "warn: retrying")),
	}, "warn", "retrying")})

	if err != nil {
		t.Fatalf("AppendEvent(notice) error = %v", err)
	}

	events, err := store.Events(ctx, session.EventsRequest{
		SessionRef: createdSession.SessionRef,
	})
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if got, want := len(events), 1; got != want {
		t.Fatalf("len(events) = %d, want %d", got, want)
	}
	if got := events[0].Text; got != "hello" {
		t.Fatalf("event text = %q, want %q", got, "hello")
	}

	allEvents, err := store.Events(ctx, session.EventsRequest{
		SessionRef:       createdSession.SessionRef,
		IncludeTransient: true,
	})
	if err != nil {
		t.Fatalf("Events(include transient) error = %v", err)
	}
	if got, want := len(allEvents), 1; got != want {
		t.Fatalf("len(allEvents) = %d, want %d; memory store must not persist transient notices", got, want)
	}
}

func TestStoreUpdateState(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{
		SessionIDGenerator: func() string { return "sess-1" },
	})
	ctx := context.Background()
	createdSession, err := store.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis",
		UserID:  "user-1",
	})

	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}

	_, err = store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: createdSession.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(state map[string]any) (map[string]any, error) {
		state["mode"] = "chat"
		return state, nil
	}})
	if err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}

	state, err := store.SnapshotState(ctx, createdSession.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	if got := state["mode"]; got != "chat" {
		t.Fatalf("state[mode] = %v, want %q", got, "chat")
	}
}

func TestStoreIsolatesNestedMetadataEventsAndState(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{SessionIDGenerator: func() string { return "sess-isolation" }})
	ctx := context.Background()
	metadata := map[string]any{"nested": map[string]any{"value": "created"}}
	created, err := store.StartSession(ctx, session.StartSessionRequest{
		AppName:  "caelis",
		UserID:   "user-1",
		Metadata: metadata,
	})

	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	metadata["nested"].(map[string]any)["value"] = "caller-mutated"
	loaded, err := store.Session(ctx, created.SessionRef)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got := loaded.Metadata["nested"].(map[string]any)["value"]; got != "created" {
		t.Fatalf("stored metadata = %v, want created", got)
	}

	event := &session.Event{
		Type: session.EventTypeToolCall,
		Tool: &session.EventTool{
			ID:    "call-1",
			Name:  "Read",
			Input: map[string]any{"nested": map[string]any{"path": "a"}},
		},
		Meta: map[string]any{"nested": map[string]any{"trace": "one"}},
	}
	if _, err := store.AppendEvent(ctx, session.AppendEventRequest{SessionRef: created.SessionRef, Event: event}); err != nil {
		t.Fatalf("AppendEvent() error = %v", err)
	}
	event.Tool.Input["nested"].(map[string]any)["path"] = "b"
	event.Meta["nested"].(map[string]any)["trace"] = "two"
	events, err := store.Events(ctx, session.EventsRequest{SessionRef: created.SessionRef})
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if got := events[0].Tool.Input["nested"].(map[string]any)["path"]; got != "a" {
		t.Fatalf("stored tool input = %v, want a", got)
	}
	if got := events[0].Meta["nested"].(map[string]any)["trace"]; got != "one" {
		t.Fatalf("stored event meta = %v, want one", got)
	}

	state := map[string]any{"nested": map[string]any{"items": []any{"original"}}}
	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: created.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(map[string]any) (map[string]any, error) { return state, nil }}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}
	state["nested"].(map[string]any)["items"].([]any)[0] = "caller-mutated"
	snapshot, err := store.SnapshotState(ctx, created.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	snapshot["nested"].(map[string]any)["items"].([]any)[0] = "snapshot-mutated"
	stable, err := store.SnapshotState(ctx, created.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState(stable) error = %v", err)
	}
	if got := stable["nested"].(map[string]any)["items"].([]any)[0]; got != "original" {
		t.Fatalf("stored nested state = %v, want original", got)
	}
}

func TestStoreUpdateStateErrorRollsBackNestedMutation(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{SessionIDGenerator: func() string { return "sess-rollback" }})
	ctx := context.Background()
	created, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "user-1"})
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: created.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(map[string]any) (map[string]any, error) {
		return map[string]any{"nested": map[string]any{"value": "before"}}, nil
	}}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}
	wantErr := errors.New("reject update")
	_, err = store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: created.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(state map[string]any) (map[string]any, error) {
		state["nested"].(map[string]any)["value"] = "after"
		return state, wantErr
	}})
	if !errors.Is(err, wantErr) {
		t.Fatalf("UpdateState() error = %v, want %v", err, wantErr)
	}
	state, err := store.SnapshotState(ctx, created.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	if got := state["nested"].(map[string]any)["value"]; got != "before" {
		t.Fatalf("state after failed update = %v, want before", got)
	}
}

func TestStoreRejectsInvalidJSONStateWithoutMutation(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{SessionIDGenerator: func() string { return "sess-invalid-state" }})
	ctx := context.Background()
	created, err := store.StartSession(ctx, session.StartSessionRequest{AppName: "caelis", UserID: "user-1"})
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: created.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(map[string]any) (map[string]any, error) { return map[string]any{"value": "before"}, nil }}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}
	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: created.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(map[string]any) (map[string]any, error) { return map[string]any{"value": math.NaN()}, nil }}); err == nil {
		t.Fatal("UpdateState(invalid) error = nil, want rejection")
	}
	state, err := store.SnapshotState(ctx, created.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	if got := state["value"]; got != "before" {
		t.Fatalf("state after invalid replacement = %v, want before", got)
	}
}

func TestStoreStateOperationsHandleNilStateWithoutSnapshotMutation(t *testing.T) {
	t.Parallel()

	store := NewStore(Config{
		SessionIDGenerator: func() string { return "sess-1" },
	})
	ctx := context.Background()
	createdSession, err := store.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis",
		UserID:  "user-1",
	})

	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}

	store.mu.Lock()
	record := store.sessions[createdSession.SessionID]
	record.state = nil
	revisionBefore := record.session.Revision
	updatedAtBefore := record.session.UpdatedAt
	store.mu.Unlock()

	state, err := store.SnapshotState(ctx, createdSession.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState() error = %v", err)
	}
	if state == nil || len(state) != 0 {
		t.Fatalf("SnapshotState() = %#v, want returned empty state", state)
	}

	store.mu.RLock()
	if record.state != nil {
		t.Fatalf("stored state = %#v, want nil", record.state)
	}
	if record.session.Revision != revisionBefore {
		t.Fatalf("stored revision = %d, want unchanged %d", record.session.Revision, revisionBefore)
	}
	if !record.session.UpdatedAt.Equal(updatedAtBefore) {
		t.Fatalf("stored updated_at = %v, want unchanged %v", record.session.UpdatedAt, updatedAtBefore)
	}
	store.mu.RUnlock()

	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: createdSession.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(state map[string]any) (map[string]any, error) {
		if state == nil {
			t.Fatal("UpdateState() received nil state, want empty map")
		}
		state["mode"] = "chat"
		return state, nil
	}}); err != nil {
		t.Fatalf("UpdateState() error = %v", err)
	}
	state, err = store.SnapshotState(ctx, createdSession.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState(after update) error = %v", err)
	}
	if got := state["mode"]; got != "chat" {
		t.Fatalf("state[mode] = %v, want chat", got)
	}

	if _, err := store.UpdateState(ctx, session.UpdateStateRequest{SessionRef: createdSession.SessionRef, MutationGuard: session.ControlMutationGuard(session.ControlMutationPurposeConfiguration), Update: func(map[string]any) (map[string]any, error) { return nil, nil }}); err != nil {
		t.Fatalf("UpdateState(nil) error = %v", err)
	}
	state, err = store.SnapshotState(ctx, createdSession.SessionRef)
	if err != nil {
		t.Fatalf("SnapshotState(after replace nil) error = %v", err)
	}
	if state == nil || len(state) != 0 {
		t.Fatalf("state after UpdateState(nil) = %#v, want empty map", state)
	}
}

func TestStoreControllerAndParticipantBindings(t *testing.T) {
	t.Parallel()

	service := NewStore(Config{
		SessionIDGenerator: func() string { return "sess-1" },
	})
	ctx := context.Background()
	createdSession, err := service.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis",
		UserID:  "user-1",
	})
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}

	createdSession, err = service.BindController(ctx, session.BindControllerRequest{
		SessionRef: createdSession.SessionRef,
		Binding: session.ControllerBinding{
			Kind:         session.ControllerKindACP,
			ControllerID: "copilot",
			EpochID:      "ep-1",
			Source:       "user_select",
		},
	})
	if err != nil {
		t.Fatalf("BindController() error = %v", err)
	}
	if got := createdSession.Controller.ControllerID; got != "copilot" {
		t.Fatalf("controller id = %q, want %q", got, "copilot")
	}

	createdSession, err = service.PutParticipant(ctx, session.PutParticipantRequest{
		SessionRef: createdSession.SessionRef,
		Binding: session.ParticipantBinding{
			ID:            "part-1",
			Kind:          session.ParticipantKindACP,
			Role:          session.ParticipantRoleSidecar,
			Source:        "user_attach",
			ControllerRef: "ep-1",
		},
	})
	if err != nil {
		t.Fatalf("PutParticipant() error = %v", err)
	}
	if got, want := len(createdSession.Participants), 1; got != want {
		t.Fatalf("len(participants) = %d, want %d", got, want)
	}

	createdSession, err = service.RemoveParticipant(ctx, session.RemoveParticipantRequest{
		SessionRef:    createdSession.SessionRef,
		ParticipantID: "part-1",
	})
	if err != nil {
		t.Fatalf("RemoveParticipant() error = %v", err)
	}
	if got := len(createdSession.Participants); got != 0 {
		t.Fatalf("len(participants) = %d, want 0", got)
	}
}

func ptrMessage(message model.Message) *model.Message {
	return &message
}
