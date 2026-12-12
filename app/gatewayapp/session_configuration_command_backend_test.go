package gatewayapp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/agents"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelprofile"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func TestSessionConfigurationCommandUsesObservedRevisionAndSharedLedger(t *testing.T) {
	ctx := context.Background()
	stack, active := newLocalStateTestStack(t)
	principal := appserver.Principal{ID: stack.composition.authorities.userID}
	active = mustCurrentSession(t, stack, active.SessionID)
	revision := active.Revision
	request := appserver.SessionModeRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "session-mode-ledger",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Mode: "manual",
	}

	first, err := stack.ConfigurationCommands().ConfigureSessionMode(ctx, principal, request)
	if err != nil || first.Outcome != appserver.OutcomeCommitted || first.Revision != revision+1 {
		t.Fatalf("ConfigureSessionMode() = %#v, %v", first, err)
	}
	replayed, err := stack.ConfigurationCommands().ConfigureSessionMode(ctx, principal, request)
	if err != nil || replayed != first {
		t.Fatalf("ConfigureSessionMode(replay) = %#v, %v; want %#v", replayed, err, first)
	}
	current := mustCurrentSession(t, stack, active.SessionID)
	if current.Revision != first.Revision {
		t.Fatalf("replay revision = %d, want %d", current.Revision, first.Revision)
	}

	stale := request
	stale.OperationID = "session-mode-stale"
	stale.Mode = "auto-review"
	conflicted, err := stack.ConfigurationCommands().ConfigureSessionMode(ctx, principal, stale)
	if !errors.Is(err, session.ErrRevisionConflict) || conflicted.Outcome != appserver.OutcomeConflicted || conflicted.Revision != current.Revision {
		t.Fatalf("ConfigureSessionMode(stale) = %#v, %v", conflicted, err)
	}
}

func TestSessionModelCommandDoesNotChangeHostDefaultOrConfigurationRevision(t *testing.T) {
	ctx := context.Background()
	stack, active := newLocalStateTestStack(t)
	principal := appserver.Principal{ID: stack.composition.authorities.userID}
	active = mustCurrentSession(t, stack, active.SessionID)
	hostRevision, err := stack.ControlStatus().ConfigurationRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hostDefault := stack.composition.lookup.DefaultID()
	revision := active.Revision

	result, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "session-model-only",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Model: hostDefault,
	})
	if err != nil || result.Outcome != appserver.OutcomeCommitted || result.Revision != revision+1 {
		t.Fatalf("UseSessionModel() = %#v, %v", result, err)
	}
	if got := stack.composition.lookup.DefaultID(); got != hostDefault {
		t.Fatalf("Host default = %q, want unchanged %q", got, hostDefault)
	}
	if got, err := stack.ControlStatus().ConfigurationRevision(ctx); err != nil || got != hostRevision {
		t.Fatalf("Host configuration revision = %d, %v; want %d", got, err, hostRevision)
	}
	state, err := stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if got := kernel.CurrentModelAlias(state); got != hostDefault {
		t.Fatalf("Session model = %q, want %q", got, hostDefault)
	}
}

func TestSessionModelCommandPersistsExplicitFastMode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	stack, active := newLocalStateTestStack(t)
	principal := appserver.Principal{ID: stack.composition.authorities.userID}
	// This native API connection predates the retired onboarding entry.
	if _, err := stack.connectTestModel(ModelConfig{
		Provider: "openai", Model: "gpt-6-sol", BaseURL: "https://api.openai.com/v1", Token: "fast-fixture-secret",
		ReasoningEffort: "xhigh", ReasoningLevels: []string{"low", "high", "xhigh"},
	}); err != nil {
		t.Fatal(err)
	}

	active = mustCurrentSession(t, stack, active.SessionID)
	revision := active.Revision
	selected, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: appserver.WriteBase{
			OperationID: "session-fast-select", SessionID: active.SessionID, ExpectedRevision: &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Model: "openai/gpt-6-sol", ReasoningEffort: "xhigh", FastMode: true,
	})
	if err != nil || selected.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("UseSessionModel(fast) = %#v, %v", selected, err)
	}
	state, err := stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if fast, ok := kernel.CurrentModelFastMode(state); !ok || !fast {
		t.Fatalf("persisted fast mode = %v, %v; want explicit true in %#v", fast, ok, state)
	}
	runtimeState, err := stack.ControlStatus().SessionRuntimeState(ctx, active.SessionRef)
	if err != nil || !runtimeState.FastMode {
		t.Fatalf("SessionRuntimeState() = %#v, %v; want fast mode", runtimeState, err)
	}

	active = mustCurrentSession(t, stack, active.SessionID)
	revision = active.Revision
	standard, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: appserver.WriteBase{
			OperationID: "session-fast-disable", SessionID: active.SessionID, ExpectedRevision: &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Model: "openai/gpt-6-sol", ReasoningEffort: "xhigh",
	})
	if err != nil || standard.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("UseSessionModel(default speed) = %#v, %v", standard, err)
	}
	state, err = stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if fast, ok := kernel.CurrentModelFastMode(state); !ok || fast {
		t.Fatalf("persisted fast mode = %v, %v; want explicit false in %#v", fast, ok, state)
	}

	active = mustCurrentSession(t, stack, active.SessionID)
	revision = active.Revision
	rejected, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: appserver.WriteBase{
			OperationID: "session-fast-unsupported", SessionID: active.SessionID, ExpectedRevision: &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Model: "ollama/llama3", ReasoningEffort: "none", FastMode: true,
	})
	if err == nil || rejected.Outcome != appserver.OutcomeRejected {
		t.Fatalf("UseSessionModel(unsupported fast) = %#v, %v", rejected, err)
	}
}

func TestSessionModelCommandCanClearLocalSelection(t *testing.T) {
	ctx := context.Background()
	stack, active := newLocalStateTestStack(t)
	principal := appserver.Principal{ID: stack.composition.authorities.userID}
	active = mustCurrentSession(t, stack, active.SessionID)
	revision := active.Revision

	result, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "session-model-clear",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Clear: true,
	})
	if err != nil || result.Outcome != appserver.OutcomeCommitted || result.Revision != revision+1 {
		t.Fatalf("UseSessionModel(clear) = %#v, %v", result, err)
	}
	state, err := stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if got := kernel.CurrentModelAlias(state); got != "" {
		t.Fatalf("Session model after clear = %q, want empty", got)
	}
}

func TestSessionPresentationAndApprovalCommandsKeepIndependentStateKeys(t *testing.T) {
	ctx := context.Background()
	stack, active := newStackWithAssemblyForToolTest(t, assembly.ResolvedAssembly{
		Modes: []assembly.ModeConfig{{ID: "focus", Name: "Focus"}},
		Configs: []assembly.ConfigOption{{
			ID: "tone", Name: "Tone", DefaultValue: "quiet",
			Options: []assembly.ConfigSelectOption{{Value: "quiet", Name: "Quiet"}, {Value: "loud", Name: "Loud"}},
		}},
	})
	principal := appserver.Principal{ID: stack.composition.authorities.userID}
	active = mustCurrentSession(t, stack, active.SessionID)

	revision := active.Revision
	mode, err := stack.ConfigurationCommands().ConfigureSessionPresentationMode(ctx, principal, appserver.SessionPresentationModeRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "presentation-mode-focus",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Mode: "focus",
	})
	if err != nil || mode.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("ConfigureSessionPresentationMode() = %#v, %v", mode, err)
	}

	active = mustCurrentSession(t, stack, active.SessionID)
	revision = active.Revision
	config, err := stack.ConfigurationCommands().ConfigureSessionPresentation(ctx, principal, appserver.SessionPresentationConfigRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "presentation-config-tone",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		ConfigID: "tone",
		Value:    "loud",
	})
	if err != nil || config.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("ConfigureSessionPresentation() = %#v, %v", config, err)
	}

	active = mustCurrentSession(t, stack, active.SessionID)
	revision = active.Revision
	approval, err := stack.ConfigurationCommands().ConfigureSessionMode(ctx, principal, appserver.SessionModeRequest{
		WriteBase: appserver.WriteBase{
			OperationID:             "approval-mode-manual",
			SessionID:               active.SessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: active.Controller.EpochID,
		},
		Mode: "manual",
	})
	if err != nil || approval.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("ConfigureSessionMode() = %#v, %v", approval, err)
	}

	state, err := stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if got := assembly.CurrentModeID(state); got != "focus" {
		t.Fatalf("presentation mode = %q, want focus", got)
	}
	if got := assembly.CurrentConfigValues(state)["tone"]; got != "loud" {
		t.Fatalf("presentation tone = %q, want loud", got)
	}
	if got := kernel.CurrentSessionModeOrDefault(state, "auto-review"); got != "manual" {
		t.Fatalf("approval mode = %q, want manual", got)
	}
}

func TestACPOptionsUseLiveValuesAndConsumeOneRevision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{})
	principal := appserver.Principal{ID: stack.UserID()}
	peer := modelOptionTestPeer("remote-options", "fixture", filepath.Join(t.TempDir(), "calls"))
	catalog, profiles := disconnectTestCatalog(agents.Connection{ID: "peer", Launcher: peer}, "peer", "fixture")
	doc, err := stack.composition.authorities.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.ExternalAgents = catalog
	doc.ModelProfiles, err = modelprofile.Upsert(doc.ModelProfiles, profiles.Profiles...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stack.composition.authorities.store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	active, err := startGatewayAppTestSession(ctx, stack, "acp-options")
	if err != nil {
		t.Fatal(err)
	}
	rt, release := activateHeldSessionRuntime(t, stack, active.SessionID)
	defer release()
	base := func(op string) appserver.WriteBase {
		current := mustCurrentSession(t, stack, active.SessionID)
		return appserver.WriteBase{OperationID: op, SessionID: active.SessionID, ExpectedRevision: &current.Revision, ExpectedControllerEpoch: current.Controller.EpochID}
	}
	result, err := stack.ConfigurationCommands().UseSessionModel(ctx, principal, appserver.SessionModelRequest{
		WriteBase: base("select"), Model: profiles.Profiles[0].ID,
	})
	if err != nil || result.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("handoff = %+v, %v", result, err)
	}
	active, err = stack.composition.updateSessionStateAtRevision(ctx, active.SessionRef, result.Revision, func(state map[string]any) (map[string]any, error) {
		if state == nil {
			state = make(map[string]any)
		}
		state["gateway.controller_config_mode"] = "stale"
		state["gateway.controller_config_model"] = "stale"
		state["extension"] = "keep"
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// First retire the legacy copies, then prove a clean Session still advances.
	for _, mode := range []string{"manual", "auto-review"} {
		req := appserver.SessionControllerModeRequest{WriteBase: base("set-" + mode), ConfigID: "mode", Value: mode}
		got, err := stack.ConfigurationCommands().ConfigureSessionControllerMode(ctx, principal, req)
		if err != nil || got.Outcome != appserver.OutcomeCommitted || got.Revision != *req.ExpectedRevision+1 {
			t.Fatalf("set %s = %+v, %v", mode, got, err)
		}
		replay, err := stack.ConfigurationCommands().ConfigureSessionControllerMode(ctx, principal, req)
		if err != nil || replay != got {
			t.Fatalf("replay = %+v, %v", replay, err)
		}
		status, found, err := rt.instance.ACPControllerStatus(ctx, active.SessionRef)
		if err != nil || !found || status.Mode != mode {
			t.Fatalf("live mode = %q, found=%t, %v", status.Mode, found, err)
		}
		current := mustCurrentSession(t, stack, active.SessionID)
		if current.Revision != got.Revision || current.Controller.EpochID != active.Controller.EpochID ||
			current.Controller.Placement.Fingerprint != active.Controller.Placement.Fingerprint || current.Controller.RemoteSessionID != "remote-options" {
			t.Fatalf("after replay: revision = %d, binding = %+v", current.Revision, current.Controller)
		}
	}
	state, err := stack.composition.sessions.SnapshotState(ctx, active.SessionRef)
	if err != nil || state["extension"] != "keep" {
		t.Fatalf("extension = %v, %v", state["extension"], err)
	}
	for key := range state {
		if strings.HasPrefix(key, "gateway.controller_config_") {
			t.Errorf("stored redundant controller state %q", key)
		}
	}

	if err := rt.instance.currentACPManager().Deactivate(ctx, active.SessionRef); err != nil {
		t.Fatal(err)
	}
	dormant := appserver.SessionControllerModeRequest{WriteBase: base("dormant"), ConfigID: "mode", Value: "manual"}
	rejected, err := stack.ConfigurationCommands().ConfigureSessionControllerMode(ctx, principal, dormant)
	if errorcode.CodeOf(err) != errorcode.InvalidArgument || rejected.Outcome != appserver.OutcomeRejected ||
		rejected.Revision != *dormant.ExpectedRevision || !strings.Contains(err.Error(), "active ACP controller Runtime is unavailable") {
		t.Fatalf("dormant controller = %+v, %v", rejected, err)
	}
}

func TestACPSelectionStateErrorTreatsPostCommitFailureAsCommitted(t *testing.T) {
	fault := errors.New("post-commit reporting failure")
	if err := classifyACPSelectionStateError("mode", &session.CommittedError{Err: fault}); err != nil {
		t.Fatalf("committed selection = %v, want nil", err)
	}
	err := classifyACPSelectionStateError("model", fault)
	var outcome *appserver.OutcomeError
	if !errors.As(err, &outcome) || outcome.Outcome != appserver.OutcomeUnknown || !errors.Is(err, fault) {
		t.Fatalf("uncommitted selection = %v, want unknown outcome with cause", err)
	}
}

func mustCurrentSession(t *testing.T, stack *Stack, sessionID string) session.Session {
	t.Helper()
	active, err := stack.composition.sessions.Session(context.Background(), session.SessionRef{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	return active
}
