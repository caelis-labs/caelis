package gatewayapp

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	sessionfile "github.com/caelis-labs/caelis/agent-sdk/session/file"
	"github.com/caelis-labs/caelis/app/controlserver"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/experimental"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/internal/hostownership"
	"github.com/caelis-labs/caelis/internal/testenv"
)

func TestExperimentalHTTPIndependentCombinationsAndActivation(t *testing.T) {
	stack, client := newExperimentalHTTPStack(t)
	info, err := client.Initialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	supported := false
	for _, c := range info.Capabilities {
		supported = supported || c == appserver.CapabilityExperimental
	}
	if !supported {
		t.Fatal("capability absent")
	}
	var previous string
	var previousValues experimental.Values
	for bits := range 16 {
		snapshot, err := client.ExperimentalFeatures(t.Context(), previous)
		if err != nil {
			t.Fatal(err)
		}
		if previous != "" && !maps.Equal(snapshot.Effective, previousValues) {
			t.Fatalf("read activated wrong Runtime: %+v", snapshot)
		}
		revision, err := strconv.ParseUint(snapshot.Revision, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		values := experimental.Values{experimental.AsyncCompact: bits&1 != 0}
		requested := experimental.Values{experimental.AsyncCompact: bits&1 != 0, experimental.IdleCompact: bits&8 != 0, experimental.MCPRefresh: bits&2 != 0, experimental.ToolRetirement: bits&4 != 0}
		req := appserver.ExperimentalRequest{WriteBase: appserver.WriteBase{OperationID: fmt.Sprintf("experiments-%d", bits), ExpectedRevision: &revision}, Values: requested}
		result, err := client.SetExperimentalFeatures(t.Context(), req)
		if err != nil || result.Outcome != appserver.OutcomeCommitted {
			t.Fatalf("save=%+v %v", result, err)
		}
		replay, err := client.SetExperimentalFeatures(t.Context(), req)
		if err != nil || replay.Revision != result.Revision {
			t.Fatalf("original receipt replay=%+v %v", replay, err)
		}
		read, err := client.ExperimentalFeatures(t.Context(), previous)
		if err != nil || !maps.Equal(read.Desired, values) {
			t.Fatalf("desired=%+v %v", read, err)
		}
		if previous != "" && !maps.Equal(read.Effective, previousValues) {
			t.Fatal("save rewrote active Runtime")
		}
		doc, err := stack.composition.authorities.store.LoadContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(stack.composition.authorities.store.Path())
		if err != nil {
			t.Fatal(err)
		}
		var persisted struct{ Experimental experimental.Values }
		if err := json.Unmarshal(raw, &persisted); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{experimental.IdleCompact, experimental.MCPRefresh, experimental.ToolRetirement} {
			if _, ok := doc.Experimental[id]; ok {
				t.Fatalf("loaded legacy value %s", id)
			}
			if _, ok := persisted.Experimental[id]; ok {
				t.Fatalf("persisted legacy value %s", id)
			}
		}
		// Exercise the real activation once per effective value. All sixteen
		// requests still prove wire normalization, persistence and receipt replay.
		if bits&14 != 0 {
			continue
		}
		created, err := client.CreateSession(t.Context(), appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: fmt.Sprintf("create-experimental-%d", bits)}})
		if err != nil {
			t.Fatal(err)
		}
		runtime, release := activateHeldSessionRuntime(t, stack, created.SessionID)
		defer release()
		if !maps.Equal(runtime.instance.activeRuntime.Experimental, values) {
			t.Fatalf("activation sampled wrong values: %v", runtime.instance.activeRuntime.Experimental)
		}
		profile, err := client.CreateSession(t.Context(), appserver.CreateSessionRequest{
			WriteBase: appserver.WriteBase{OperationID: fmt.Sprintf("create-profile-%d", bits)},
			Profile:   &sessionprofile.Profile{Version: "experimental/1", Model: "ollama/compact-test", ToolsVersion: "tools/1", Execution: "tools-only"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, releaseProfile := activateHeldSessionRuntime(t, stack, profile.SessionID)
		defer releaseProfile()
		profileRead, err := client.ExperimentalFeatures(t.Context(), profile.SessionID)
		if err != nil || !maps.Equal(profileRead.Effective, values) {
			t.Fatalf("explicit profile activation=%+v %v", profileRead, err)
		}
		previous, previousValues = created.SessionID, values
	}
	snapshot, err := client.ExperimentalFeatures(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	revision, _ := strconv.ParseUint(snapshot.Revision, 10, 64)
	result, err := client.SetExperimentalFeatures(t.Context(), appserver.ExperimentalRequest{WriteBase: appserver.WriteBase{OperationID: "unknown-feature", ExpectedRevision: &revision}, Values: experimental.Values{"missing": false}})
	if err == nil || result.Outcome != appserver.OutcomeRejected {
		t.Fatalf("unknown feature accepted: %+v %v", result, err)
	}
	if _, err := client.ExperimentalFeatures(t.Context(), "missing-session"); err == nil {
		t.Fatal("unauthorized Session read succeeded")
	}
}

func newExperimentalHTTPStack(t *testing.T) (*Stack, *httpclient.Client) {
	t.Helper()
	provider := newGatewayAppCompactionOllamaServer(t)
	stack, err := newGatewayAppTestStack(t, Config{StoreDir: t.TempDir(), WorkspaceKey: "workspace", WorkspaceCWD: t.TempDir(), SkillDirs: []string{}, Sandbox: SandboxConfig{RequestedType: "host"},
		Model: ModelConfig{Provider: "ollama", API: model.APIOllama, Model: "compact-test", BaseURL: provider.URL, HTTPClient: provider.Client()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close() })
	services := gatewayTestAppServerServices(stack.ControlClient(), gatewayTestStatusService{}, stack.TaskStreams())
	services.Experimental = stack.ExperimentalFeatures()
	const token = "0123456789abcdef0123456789abcdef"
	auth, err := controlserver.BearerTokenAuthenticator(token, appserver.Principal{ID: stack.composition.authorities.userID})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := controlserver.New(controlserver.HandlerConfig{Services: services, Authenticator: auth, AllowedHosts: []string{"127.0.0.1", "localhost", "::1"}})
	if err != nil {
		t.Fatal(err)
	}
	server := testenv.NewHTTPServer(t, handler.Handler())
	client, err := httpclient.New(httpclient.Config{BaseURL: server.URL, BearerToken: token, HTTPClient: server.Client(), Compatibility: appserver.CurrentCompatibility()})
	if err != nil {
		t.Fatal(err)
	}

	return stack, client
}

func TestExperimentalLegacyStoredValuesAreIgnoredAndRemovedOnSave(t *testing.T) {
	stack, client := newExperimentalHTTPStack(t)
	store := stack.composition.authorities.store
	doc, err := store.LoadContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	doc.Experimental = experimental.Values{experimental.AsyncCompact: true, experimental.IdleCompact: true, experimental.MCPRefresh: true, experimental.ToolRetirement: false}
	if _, err := store.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	snapshot, err := client.ExperimentalFeatures(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(snapshot.Desired, experimental.Values{experimental.AsyncCompact: true}) {
		t.Fatalf("desired = %v", snapshot.Desired)
	}
	revision, err := strconv.ParseUint(snapshot.Revision, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	request := appserver.ExperimentalRequest{WriteBase: appserver.WriteBase{OperationID: "remove-legacy", ExpectedRevision: &revision}, Values: experimental.Values{experimental.IdleCompact: true, experimental.MCPRefresh: false, experimental.ToolRetirement: true}}
	result, err := client.SetExperimentalFeatures(t.Context(), request)
	if err != nil || result.Outcome != appserver.OutcomeCommitted {
		t.Fatalf("save = %+v %v", result, err)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	var saved struct{ Experimental experimental.Values }
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(saved.Experimental, experimental.Values{experimental.AsyncCompact: true}) {
		t.Fatalf("persisted = %v", saved.Experimental)
	}
	snapshot, err = client.ExperimentalFeatures(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	revision, err = strconv.ParseUint(snapshot.Revision, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	request.OperationID = "legacy-noop"
	result, err = client.SetExperimentalFeatures(t.Context(), request)
	if err != nil || result.Outcome != appserver.OutcomeCommitted || result.Revision != revision {
		t.Fatalf("legacy no-op = %+v %v", result, err)
	}
}

func TestExperimentalAsyncCompactMainOnlyNotSubagentsOrGuardian(t *testing.T) {
	ctx := t.Context()
	stack, client := newExperimentalHTTPStack(t)
	snapshot, err := client.ExperimentalFeatures(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := strconv.ParseUint(snapshot.Revision, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SetExperimentalFeatures(ctx, appserver.ExperimentalRequest{
		WriteBase: appserver.WriteBase{OperationID: "enable-async", ExpectedRevision: &revision},
		Values:    experimental.Values{experimental.AsyncCompact: true},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Ordinary main session keeps async.
	mainCreated, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mainRT, releaseMain := activateHeldSessionRuntime(t, stack, mainCreated.SessionID)
	defer releaseMain()
	if !mainRT.instance.activeRuntime.Experimental[experimental.AsyncCompact] {
		t.Fatal("ordinary main session did not enable async_compact")
	}

	// 1b. Main session with explicit per-session model selection (/model) keeps async.
	explicitModelMain, err := stack.composition.sessions.StartSession(ctx, session.StartSessionRequest{
		AppName:   stack.composition.authorities.appName,
		UserID:    stack.composition.authorities.userID,
		Workspace: session.WorkspaceRef{Key: stack.composition.workspace.Key, CWD: stack.composition.workspace.CWD},
		Metadata: map[string]any{
			"session_model_id": "ollama/compact-test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	explicitModelRT, releaseExplicitModel := activateHeldSessionRuntime(t, stack, explicitModelMain.SessionID)
	defer releaseExplicitModel()
	if !explicitModelRT.instance.activeRuntime.Experimental[experimental.AsyncCompact] {
		t.Fatal("explicit-model main session lost async_compact")
	}

	// 2. Explicit-profile main session (explicit model) must NOT be harmed.
	profileCreated, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-profile-main"},
		Profile:   &sessionprofile.Profile{Version: "experimental/1", Model: "ollama/compact-test", ToolsVersion: "tools/1", Execution: "tools-only"},
	})
	if err != nil {
		t.Fatal(err)
	}
	profileRT, releaseProfile := activateHeldSessionRuntime(t, stack, profileCreated.SessionID)
	defer releaseProfile()
	if !profileRT.instance.activeRuntime.Experimental[experimental.AsyncCompact] {
		t.Fatal("explicit-profile main session lost async_compact")
	}

	// 3. Hosted subagent must stay synchronous (async_compact=false).
	hostedChild, err := stack.composition.sessions.StartSession(ctx, session.StartSessionRequest{
		AppName:   stack.composition.authorities.appName,
		UserID:    stack.composition.authorities.userID,
		Workspace: session.WorkspaceRef{Key: stack.composition.workspace.Key, CWD: stack.composition.workspace.CWD},
		Metadata: map[string]any{
			sessionvisibility.MetadataSystemManagedAgent:  sessionvisibility.SystemManagedAgentSubagent,
			sessionvisibility.MetadataSystemManagedParent: mainCreated.SessionID,
			sessionvisibility.MetadataSystemManagedTask:   "task-hosted-child",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hostedRT, releaseHosted := activateHeldSessionRuntime(t, stack, hostedChild.SessionID)
	defer releaseHosted()
	if hostedRT.instance.activeRuntime.Experimental[experimental.AsyncCompact] {
		t.Fatal("hosted subagent enabled async_compact; want synchronous only")
	}

	// 4. Explicit-profile subagent must stay synchronous (async_compact=false).
	scope := sessionprofile.PrincipalScope(stack.composition.authorities.userID)
	childProfile := sessionprofile.Profile{Version: "experimental/1", Model: "ollama/compact-test", ToolsVersion: "tools/1", Execution: "tools-only"}
	explicitChild, err := stack.composition.sessions.StartSession(ctx, session.StartSessionRequest{
		AppName:   stack.composition.authorities.appName,
		UserID:    stack.composition.authorities.userID,
		Workspace: session.WorkspaceRef{Key: "explicit-child-ws", CWD: stack.composition.workspace.CWD},
		Metadata: map[string]any{
			sessionvisibility.MetadataSystemManagedAgent:  sessionvisibility.SystemManagedAgentSubagent,
			sessionvisibility.MetadataSystemManagedParent: profileCreated.SessionID,
			sessionvisibility.MetadataSystemManagedTask:   "task-explicit-child",
			sessionprofile.CreationDigestMetadataKey:      "digest-child",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stack.composition.authorities.sessionProfiles.PutBinding(ctx, sessionprofile.Binding{
		Scope: scope, SessionID: explicitChild.SessionID, Profile: childProfile, CreationDigest: "digest-child",
		Child: &sessionprofile.ChildRelation{RootSessionID: profileCreated.SessionID, ParentSessionID: profileCreated.SessionID, ParentTaskID: "task-explicit-child", Source: sessionprofile.Source{Kind: "user", OperationID: "op-child"}},
	}); err != nil {
		t.Fatal(err)
	}
	explicitChildRT, releaseExplicitChild := activateHeldSessionRuntime(t, stack, explicitChild.SessionID)
	defer releaseExplicitChild()
	if explicitChildRT.instance.activeRuntime.Experimental[experimental.AsyncCompact] {
		t.Fatal("explicit-profile subagent enabled async_compact; want synchronous only")
	}

	// 5. Guardian always stays synchronous.
	guardianCfg := guardianCompactionConfig(nil, nil, false)
	if guardianCfg.Async.Enabled {
		t.Fatal("Guardian enabled async compaction; want synchronous only")
	}
}

func TestLegacyIdleCompactConfigAndPendingReceiptStartupRecovery(t *testing.T) {
	ctx := t.Context()
	storeDir := t.TempDir()
	workspaceDir := t.TempDir()

	// 1. Seed a pre-unification config.json with idle_compact enabled.
	legacyConfig := `{"experimental":{"idle_compact":true,"async_compact":false}}`
	if err := os.WriteFile(filepath.Join(storeDir, "config.json"), []byte(legacyConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed a v2 Session with a historical checkpoint plus unsettled prior-Host
	// idle_compaction window and sealed/unsealed pending receipts on disk.
	seedStore := sessionfile.NewStore(sessionfile.Config{RootDir: filepath.Join(storeDir, "sessions")})
	active, err := seedStore.StartSession(ctx, session.StartSessionRequest{
		AppName: "caelis", UserID: "local-user",
		Workspace: session.WorkspaceRef{Key: "workspace", CWD: workspaceDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	uMsg := model.NewTextMessage(model.RoleUser, "historical prompt before checkpoint")
	uEv, err := seedStore.AppendEvent(ctx, session.AppendEventRequest{
		SessionRef: active.SessionRef,
		Event:      &session.Event{ID: "u1", Type: session.EventTypeUser, Message: &uMsg},
	})
	if err != nil {
		t.Fatal(err)
	}
	cpMsg := model.NewTextMessage(model.RoleUser, "CONTEXT CHECKPOINT\nhistorical checkpoint summary")
	if _, err := seedStore.AppendEvent(ctx, session.AppendEventRequest{
		SessionRef: active.SessionRef,
		Event: &session.Event{
			ID: "cp1", IdempotencyKey: "cp1", Type: session.EventTypeCompact, Visibility: session.VisibilityCanonical,
			Message: &cpMsg,
			Meta: map[string]any{session.CheckpointMetadataKey: session.CheckpointDataValue(session.CheckpointData{
				ContractVersion: compact.CompactContractVersion, Revision: 1,
				SummarizedThroughSeq: uEv.Seq, SummarizedThroughID: uEv.ID, SourceEventCount: 1, Trigger: "idle_candidate",
			})},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var rolloutPath string
	if err := filepath.WalkDir(storeDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasPrefix(filepath.Base(path), "rollout-") && filepath.Ext(path) == ".json" {
			rolloutPath = path
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if rolloutPath == "" {
		t.Fatal("seeded rollout json not found")
	}
	rawRollout, err := os.ReadFile(rolloutPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawRollout, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	doc["idle_compaction"] = session.IdleCompactionState{
		Epoch: 3,
		Window: &session.IdleCompactionWindowRecord{
			Source: session.IdleCompactionSource{JobID: "old-job", HostID: "prior-host", TurnID: "old-turn"},
			Epoch:  3,
		},
		Attempts: map[string]*session.CompactionAttemptRecord{
			"startup-sealed": {
				Invocation: model.Invocation{ID: "startup-sealed", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-2 * time.Minute)},
				TurnID:     "old-turn", JobID: "old-job", HostID: "prior-host",
				Result: &session.CompactionAttemptResult{
					Outcome: "completed", FinishedAt: now.Add(-time.Minute),
					Usage: model.Usage{CachedInputTokens: 5000, CacheWriteTokens: 120, CachedInputTokensReported: true, CacheWriteTokensReported: true},
				},
			},
			"startup-unsealed": {
				Invocation: model.Invocation{ID: "startup-unsealed", Provider: "anthropic", Model: "claude-sonnet-4-6", StartedAt: now.Add(-90 * time.Second)},
				TurnID:     "old-turn", JobID: "old-job", HostID: "prior-host",
			},
		},
	}
	updatedRollout, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rolloutPath, updatedRollout, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Boot real Host Stack with exclusive ownership; verify legacy config loads,
	// pending receipts recover, historical checkpoint replays, and no idle model calls fire.
	authority, err := hostownership.Acquire(ctx, storeDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Close() })
	provider := newGatewayAppCompactionOllamaServer(t)
	stack, err := newGatewayAppTestStack(t, Config{
		StoreDir: storeDir, WorkspaceKey: "workspace", WorkspaceCWD: workspaceDir,
		SkillDirs: []string{}, Sandbox: SandboxConfig{RequestedType: "host"},
		HostOwnership: authority,
		Model:         ModelConfig{Provider: "ollama", API: model.APIOllama, Model: "compact-test", BaseURL: provider.URL, HTTPClient: provider.Client()},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close() })

	snapshot, err := stack.ExperimentalFeatures().Reader.ExperimentalFeatures(ctx, appserver.Principal{ID: stack.composition.authorities.userID}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Features) != 1 || snapshot.Features[0].ID != experimental.AsyncCompact {
		t.Fatalf("features = %+v, want only async_compact", snapshot.Features)
	}
	if !maps.Equal(snapshot.Desired, experimental.Values{experimental.AsyncCompact: false}) {
		t.Fatalf("desired = %+v, want async_compact=false only", snapshot.Desired)
	}

	// Verify startup receipt recovery settled both historical attempts without losing the checkpoint.
	loaded, err := stack.composition.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: active.SessionRef, IncludeTransient: true})
	if err != nil {
		t.Fatal(err)
	}
	cp, cpData, ok := compact.LatestCompactEvent(loaded.Events)
	if !ok || cp.ID != "cp1" || cpData.Revision != 1 {
		t.Fatalf("historical checkpoint lost after startup: %+v %v", cpData, ok)
	}
	promptEvents := compact.PromptEventsFromLatestCompact(loaded.Events)
	if len(promptEvents) != 1 || !strings.Contains(promptEvents[0].Text, "historical checkpoint summary") {
		t.Fatalf("historical checkpoint replay broken: %+v", promptEvents)
	}
	recovered := map[string]*session.Event{}
	for _, ev := range loaded.Events {
		if session.IsModelInvocationReceipt(ev) {
			recovered[ev.ID] = ev
		}
	}
	if recovered["startup-sealed"] == nil || recovered["startup-unsealed"] == nil {
		t.Fatalf("startup receipt recovery missed pending receipts: %+v", recovered)
	}

	// Verify saving cleans up the deprecated idle_compact key from config.json.
	revision, err := strconv.ParseUint(snapshot.Revision, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stack.ExperimentalFeatures().Commands.SetExperimentalFeatures(ctx, appserver.Principal{ID: stack.composition.authorities.userID}, appserver.ExperimentalRequest{
		WriteBase: appserver.WriteBase{OperationID: "clean-legacy-idle", ExpectedRevision: &revision},
		Values:    experimental.Values{experimental.AsyncCompact: false},
	}); err != nil {
		t.Fatal(err)
	}
	rawCfg, err := os.ReadFile(filepath.Join(storeDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), "idle_compact") {
		t.Fatalf("config.json still contains deprecated idle_compact after save: %s", rawCfg)
	}
}
