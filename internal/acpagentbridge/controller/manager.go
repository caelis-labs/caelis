package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	sdkplacement "github.com/caelis-labs/caelis/agent-sdk/placement"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/control/acppermission"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/authentication"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/endpoint"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpcleanup"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpingress"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acputil"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/sessionconfig"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/subagent"
	"github.com/caelis-labs/caelis/internal/acpbridge"
)

type Config struct {
	Registry          *subagent.Registry
	ClientInfo        *acpsdk.Implementation
	Clock             func() time.Time
	EndpointResolver  endpoint.Resolver
	PlacementResolver subagent.PlacementResolver
	SessionPreparer   subagent.SessionPreparer
	Collaboration     CollaborationResolver
}

type Manager struct {
	registry          *subagent.Registry
	clientInfo        *acpsdk.Implementation
	clock             func() time.Time
	startClient       clientStarter
	endpointResolver  endpoint.Resolver
	placementResolver subagent.PlacementResolver
	sessionPreparer   subagent.SessionPreparer
	collaboration     CollaborationResolver

	counter atomic.Uint64

	mu           sync.RWMutex
	controllers  map[string]*controllerRun
	participants map[participantRunKey]*participantRun
}

type participantRunKey struct {
	sessionID     string
	participantID string
}

type clientStarter func(
	ctx context.Context,
	cwd string,
	cfg subagent.AgentConfig,
	resumeRemoteSessionID string,
	onUpdate func(client.UpdateEnvelope),
	onPermission func(context.Context, client.RequestPermissionRequest) (client.RequestPermissionResponse, error),
) (*client.Client, string, controllerClientState, error)

type controllerRun struct {
	parentSessionID       string
	agent                 string
	cfg                   subagent.AgentConfig
	cwd                   string
	client                *client.Client
	remoteSessionID       string
	supportsClose         bool
	supportsSteering      bool
	authenticationMethods []controlagents.AuthenticationMethod
	promptCapabilities    acpsdk.PromptCapabilities
	binding               session.ControllerBinding
	context               session.ContextTransfer
	contextPending        bool
	contextFresh          bool
	contextSyncSeq        uint64

	operationMu         sync.Mutex
	mu                  sync.Mutex
	commands            []ControllerCommand
	configOptions       []ControllerConfigOption
	configUpdates       uint64
	reconnectConfig     *controllerReconnectConfig
	updateGeneration    uint64
	models              *client.SessionModelState
	mode                string
	legacyMode          string
	modeOptions         []ControllerMode
	legacyModeOptions   []ControllerMode
	remoteTitle         string
	turnID              string
	turnSession         session.Session
	turnStream          bool
	turnMode            string
	approvalRequester   controller.ApprovalRequester
	handle              *turnHandle
	steeringActive      bool
	steeringCancel      context.CancelFunc
	steeringUpdates     []turnHandleEvent
	turnAdmissionClosed bool
	updatedAt           time.Time
	reconnectMu         sync.Mutex
}

type controllerClientState struct {
	commands              []ControllerCommand
	configOptions         []ControllerConfigOption
	models                *client.SessionModelState
	mode                  string
	modeOptions           []ControllerMode
	agentLabel            string
	supportsClose         bool
	supportsSteering      bool
	authenticationMethods []controlagents.AuthenticationMethod
	promptCapabilities    acpsdk.PromptCapabilities
}

type participantRun struct {
	id                    string
	parentSessionID       string
	agent                 string
	client                *client.Client
	remoteSessionID       string
	binding               session.ParticipantBinding
	authentication        controlagents.Authentication
	authenticationMethods []controlagents.AuthenticationMethod
	supportsSteering      bool
	promptCapabilities    acpsdk.PromptCapabilities
	closeOnce             sync.Once
	closeErr              error

	operationMu           sync.Mutex
	mu                    sync.Mutex
	turnID                string
	turnStream            bool
	turnMode              string
	approvalRequester     controller.ApprovalRequester
	handle                *turnHandle
	steeringActive        bool
	steeringCancel        context.CancelFunc
	steeringUpdates       []turnHandleEvent
	promptAdmissionClosed bool
	updatedAt             time.Time
}

func NewManager(cfg Config) (*Manager, error) {
	if cfg.Registry == nil {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: registry is required")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	manager := &Manager{
		registry:          cfg.Registry,
		clientInfo:        cfg.ClientInfo,
		clock:             clock,
		endpointResolver:  cfg.EndpointResolver,
		placementResolver: cfg.PlacementResolver,
		sessionPreparer:   cfg.SessionPreparer,
		collaboration:     cfg.Collaboration,
		controllers:       map[string]*controllerRun{},
		participants:      map[participantRunKey]*participantRun{},
	}
	manager.startClient = manager.startACPClient
	return manager, nil
}

func (m *Manager) Activate(ctx context.Context, req controller.HandoffRequest) (session.ControllerBinding, error) {
	req = controller.NormalizeHandoffRequest(req)
	parentSessionID := strings.TrimSpace(req.Session.SessionID)
	if parentSessionID == "" {
		return session.ControllerBinding{}, fmt.Errorf("internal/acpagentbridge/controller: parent session id is required")
	}
	placement := sdkplacement.Normalize(req.Placement)
	var cfg subagent.AgentConfig
	if placement.Kind != "" {
		if err := sdkplacement.ValidateSealed(placement); err != nil {
			return session.ControllerBinding{}, fmt.Errorf("internal/acpagentbridge/controller: controller placement is invalid: %w", err)
		}
		if placement.Kind != sdkplacement.KindAgent {
			return session.ControllerBinding{}, fmt.Errorf("internal/acpagentbridge/controller: controller placement must select an Agent")
		}
		if m.placementResolver == nil {
			return session.ControllerBinding{}, fmt.Errorf("internal/acpagentbridge/controller: configured placement resolution is unavailable")
		}
		var err error
		cfg, err = m.placementResolver(ctx, task.SpawnContext{
			SessionRef: req.SessionRef,
			Session:    req.Session,
		}, task.TargetRequest{Target: task.Target{
			Selector:  placement.Agent,
			Placement: placement,
		}})
		if err != nil {
			return session.ControllerBinding{}, err
		}
		if !strings.EqualFold(strings.TrimSpace(placement.Agent), strings.TrimSpace(cfg.Name)) {
			return session.ControllerBinding{}, fmt.Errorf(
				"internal/acpagentbridge/controller: controller Agent %q does not match frozen placement Agent %q",
				strings.TrimSpace(cfg.Name),
				placement.Agent,
			)
		}
		cfg.SessionOptions = controlagents.SessionOptions{
			ModelID:                 strings.TrimSpace(placement.Model),
			ConfigValues:            maps.Clone(placement.SessionConfigValues),
			ReasoningEffortConfigID: strings.TrimSpace(placement.ReasoningEffortConfigID),
		}
	} else {
		var err error
		cfg, err = m.registry.Resolve(req.Agent)
		if err != nil {
			return session.ControllerBinding{}, err
		}
	}
	epochID, err := newControllerEpoch()
	if err != nil {
		return session.ControllerBinding{}, err
	}

	run := &controllerRun{
		parentSessionID: parentSessionID,
		agent:           strings.TrimSpace(cfg.Name),
		cfg:             cfg,
		cwd:             strings.TrimSpace(req.Session.CWD),
		binding:         controllerBinding(cfg.Name, req.Source, epochID, placement, m.clock()),
		context:         session.CloneContextTransfer(req.Context),
		contextPending:  !session.ContextTransferEmpty(req.Context),
		contextSyncSeq:  req.ContextSyncSeq,
		updatedAt:       m.clock(),
	}
	if m.collaboration != nil {
		cfg, err = m.collaboration(ctx, req.SessionRef, run.binding, cfg)
		if err != nil {
			return session.ControllerBinding{}, err
		}
		run.cfg = cfg
	}
	resumeRemoteSessionID := reusableControllerRemoteSessionID(req.Session, cfg.Name)
	client, remoteSessionID, state, err := m.startClient(withDraftPermissionHandler(ctx, run.draftPermissionHandler), req.Session.CWD, cfg, resumeRemoteSessionID,
		func(env client.UpdateEnvelope) {
			run.handleUpdate(m.clock, env)
		},
		func(ctx context.Context, in client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
			return run.permissionHandler(ctx, in)
		},
	)
	if err != nil {
		return session.ControllerBinding{}, err
	}
	contextSyncSeq := uint64(0)
	if resumeRemoteSessionID != "" && strings.EqualFold(strings.TrimSpace(remoteSessionID), resumeRemoteSessionID) {
		contextSyncSeq = req.Session.Controller.ContextSyncSeq
	} else if resumeRemoteSessionID != "" {
		run.context = session.CloneContextTransfer(req.FreshContext)
		run.contextPending = !session.ContextTransferEmpty(req.FreshContext)
		run.contextFresh = run.contextPending
		run.contextSyncSeq = req.ContextSyncSeq
	}
	run.applyStartupStateLocked(client, remoteSessionID, state, contextSyncSeq)

	m.mu.Lock()
	old := m.controllers[parentSessionID]
	m.controllers[parentSessionID] = run
	m.mu.Unlock()
	if old != nil {
		m.shutdownControllerRun(context.WithoutCancel(ctx), old, false)
	}
	return session.CloneControllerBinding(run.binding), nil
}

func (r *controllerRun) applyStartupStateLocked(client *client.Client, remoteSessionID string, state controllerClientState, contextSyncSeq uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client = client
	r.remoteSessionID = strings.TrimSpace(remoteSessionID)
	r.supportsClose = state.supportsClose
	r.supportsSteering = state.supportsSteering
	r.authenticationMethods = controlagents.CloneAuthenticationMethods(state.authenticationMethods)
	r.commands = mergeControllerCommands(r.commands, state.commands)
	r.configOptions = fillControllerConfigOptions(r.configOptions, state.configOptions)
	r.models = cloneACPSessionModelState(state.models)
	if strings.TrimSpace(r.legacyMode) == "" {
		r.legacyMode = strings.TrimSpace(state.mode)
	}
	r.mode = firstNonEmpty(currentModeFromConfigOptions(r.configOptions), r.legacyMode)
	r.legacyModeOptions = mergeControllerModes(r.legacyModeOptions, state.modeOptions)
	r.modeOptions = preferredControllerModes(r.configOptions, r.legacyModeOptions)
	r.binding.RemoteSessionID = strings.TrimSpace(remoteSessionID)
	r.binding.ContextSyncSeq = contextSyncSeq
	r.promptCapabilities = state.promptCapabilities
	if label := strings.TrimSpace(state.agentLabel); label != "" {
		r.binding.Label = label
	}
}

func (m *Manager) Deactivate(ctx context.Context, ref session.SessionRef) error {
	ref = session.NormalizeSessionRef(ref)
	if ref.SessionID == "" {
		return nil
	}
	m.mu.Lock()
	run := m.controllers[ref.SessionID]
	delete(m.controllers, ref.SessionID)
	m.mu.Unlock()
	if run != nil {
		m.shutdownControllerRun(context.WithoutCancel(ctx), run, true)
	}
	return nil
}

// ActiveControllerBinding returns the exact binding owned by the current live
// controller run, including a replacement remote Session created on reconnect.
func (m *Manager) ActiveControllerBinding(_ context.Context, ref session.SessionRef) (session.ControllerBinding, bool, error) {
	if m == nil {
		return session.ControllerBinding{}, false, nil
	}
	ref = session.NormalizeSessionRef(ref)
	m.mu.RLock()
	run := m.controllers[ref.SessionID]
	m.mu.RUnlock()
	if run == nil {
		return session.ControllerBinding{}, false, nil
	}
	run.mu.Lock()
	binding := session.CloneControllerBinding(run.binding)
	run.mu.Unlock()
	return binding, true, nil
}

// Quiesce closes every controller and participant connection owned by this
// Manager without closing durable remote Sessions. A later Runtime may resume
// them from their persisted bindings.
func (m *Manager) Quiesce(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	controllers := make([]*controllerRun, 0, len(m.controllers))
	for _, run := range m.controllers {
		controllers = append(controllers, run)
	}
	participants := make([]*participantRun, 0, len(m.participants))
	for _, run := range m.participants {
		participants = append(participants, run)
	}
	m.controllers = map[string]*controllerRun{}
	m.participants = map[participantRunKey]*participantRun{}
	m.mu.Unlock()

	var errs []error
	for _, run := range controllers {
		m.shutdownControllerRun(context.WithoutCancel(ctx), run, false)
	}
	for _, run := range participants {
		run.closePromptAdmission()
		if err := run.closeClient(context.WithoutCancel(ctx)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) RunTurn(ctx context.Context, req controller.TurnRequest) (controller.TurnHandle, error) {
	req = controller.NormalizeTurnRequest(req)
	sessionID := strings.TrimSpace(req.SessionRef.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(req.Session.SessionID)
	}
	m.mu.RLock()
	run := m.controllers[sessionID]
	m.mu.RUnlock()
	if run == nil {
		return nil, fmt.Errorf("%w for session %q", controller.ErrNotActive, sessionID)
	}
	if contentPartsContainImage(req.ContentParts) && !run.supportsPromptImages() {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: agent %q does not support image prompts", run.agent)
	}

	prompt := buildPromptParts("", req.ContentParts)
	turnCtx, cancel := context.WithCancel(ctx)
	handle := newTurnHandle(turnCtx, cancel, req.Observer)
	if err := run.beginTurn(req, handle); err != nil {
		cancel()
		return nil, err
	}
	var pendingContext session.ContextTransfer
	var pendingContextSyncSeq uint64
	var pendingContextFresh bool
	if req.ControllerTargetSessionID == "" {
		activationContext, activationContextSyncSeq, activationContextFresh := run.consumeContext()
		pendingContext, pendingContextSyncSeq, pendingContextFresh = selectControllerTurnContext(
			activationContext, activationContextSyncSeq, activationContextFresh,
			req.Context, req.FreshContext, req.ContextSyncSeq,
		)
	}
	preparedPrompt := append([]json.RawMessage(nil), prompt...)
	prompt = composeACPContextPrompt(preparedPrompt, pendingContext)
	if len(prompt) == 0 {
		run.finishTurn(handle)
		handle.finish()
		return handle, nil
	}
	go func() {
		defer handle.finish()
		attemptedContext, attemptedContextSyncSeq, attemptedContextFresh, err := m.promptControllerRun(
			turnCtx,
			run,
			preparedPrompt,
			pendingContext,
			pendingContextSyncSeq,
			pendingContextFresh,
			req,
		)
		if err != nil {
			run.restoreContext(attemptedContext, attemptedContextSyncSeq, attemptedContextFresh)
			run.finishTurn(handle)
			handle.publishError(err)
			return
		}
		run.markContextSynced(attemptedContextSyncSeq)
		run.finishTurn(handle)
	}()
	return handle, nil
}

func contentPartsContainImage(parts []model.ContentPart) bool {
	return acputil.ContentPartsContainImage(parts)
}

func (r *controllerRun) supportsPromptImages() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.promptCapabilities.Image
}

func (r *participantRun) supportsPromptImages() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.promptCapabilities.Image
}

func (m *Manager) ControllerStatus(_ context.Context, ref session.SessionRef) (ControllerStatus, bool, error) {
	ref = session.NormalizeSessionRef(ref)
	if strings.TrimSpace(ref.SessionID) == "" {
		return ControllerStatus{}, false, nil
	}
	m.mu.RLock()
	run := m.controllers[ref.SessionID]
	m.mu.RUnlock()
	if run == nil {
		return ControllerStatus{}, false, nil
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.controllerStatusLocked(ref), true, nil
}

func (m *Manager) SetControllerModel(ctx context.Context, req SetControllerModelRequest) (ControllerStatus, error) {
	req.SessionRef = session.NormalizeSessionRef(req.SessionRef)
	if strings.TrimSpace(req.SessionRef.SessionID) == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: session id is required")
	}
	m.mu.RLock()
	run := m.controllers[req.SessionRef.SessionID]
	m.mu.RUnlock()
	if run == nil {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: no active ACP controller for session %q", req.SessionRef.SessionID)
	}
	run.reconnectMu.Lock()
	defer run.reconnectMu.Unlock()
	if !m.isActiveControllerRun(run) {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller run is no longer active")
	}
	run.mu.Lock()
	actualEpoch := strings.TrimSpace(run.binding.EpochID)
	run.mu.Unlock()
	if expected := strings.TrimSpace(req.ExpectedControllerEpoch); expected != "" && actualEpoch != expected {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: expected controller epoch %q, actual %q", expected, actualEpoch)
	}
	return run.setControllerModel(ctx, req, m.clock)
}

func (m *Manager) SetControllerMode(ctx context.Context, req SetControllerModeRequest) (ControllerStatus, error) {
	req.SessionRef = session.NormalizeSessionRef(req.SessionRef)
	if strings.TrimSpace(req.SessionRef.SessionID) == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: session id is required")
	}
	m.mu.RLock()
	run := m.controllers[req.SessionRef.SessionID]
	m.mu.RUnlock()
	if run == nil {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: no active ACP controller for session %q", req.SessionRef.SessionID)
	}
	run.reconnectMu.Lock()
	defer run.reconnectMu.Unlock()
	if !m.isActiveControllerRun(run) {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller run is no longer active")
	}
	run.mu.Lock()
	actualEpoch := strings.TrimSpace(run.binding.EpochID)
	run.mu.Unlock()
	if expected := strings.TrimSpace(req.ExpectedControllerEpoch); expected != "" && actualEpoch != expected {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: expected controller epoch %q, actual %q", expected, actualEpoch)
	}
	return run.setControllerMode(ctx, req, m.clock)
}

func (m *Manager) reconnectControllerRun(ctx context.Context, run *controllerRun) (bool, error) {
	if m == nil || run == nil {
		return false, fmt.Errorf("internal/acpagentbridge/controller: controller run is unavailable")
	}
	run.operationMu.Lock()
	defer run.operationMu.Unlock()
	run.reconnectMu.Lock()
	defer run.reconnectMu.Unlock()
	if !m.isActiveControllerRun(run) {
		return false, fmt.Errorf("internal/acpagentbridge/controller: controller run is no longer active")
	}
	run.mu.Lock()
	cfg := run.cfg
	cwd := strings.TrimSpace(run.cwd)
	previousRemoteSessionID := strings.TrimSpace(run.remoteSessionID)
	contextSyncSeq := run.binding.ContextSyncSeq
	binding := session.CloneControllerBinding(run.binding)
	// Keep the last confirmed selection until a connection and its config
	// replay both succeed. The next attempt must not use a failed peer's defaults.
	if run.reconnectConfig == nil {
		desired := controllerReconnectConfigFromState(run.configOptions, run.models, run.mode)
		run.reconnectConfig = &desired
	}
	desired := *run.reconnectConfig
	run.updateGeneration++
	generation := run.updateGeneration
	oldClient := run.client
	run.mu.Unlock()
	if strings.TrimSpace(cfg.Command) == "" && strings.TrimSpace(cfg.HostedAdapterID) == "" {
		return false, fmt.Errorf("internal/acpagentbridge/controller: controller agent config is unavailable")
	}
	if oldClient != nil {
		_ = oldClient.Close(context.WithoutCancel(ctx))
	}
	if !m.isActiveControllerRun(run) {
		return false, fmt.Errorf("internal/acpagentbridge/controller: controller run is no longer active")
	}
	if m.collaboration != nil {
		var err error
		cfg, err = m.collaboration(ctx, session.SessionRef{SessionID: run.parentSessionID}, binding, cfg)
		if err != nil {
			return false, err
		}
		run.mu.Lock()
		run.cfg = cfg
		run.mu.Unlock()
	}
	resumeRemoteSessionID := previousRemoteSessionID
	retired := oldClient.PromptRouteRetired()
	if retired && cfg.SessionSetupCurrent != nil {
		return false, errors.New("the configured ACP Session cannot resume after an unconfirmed prompt cancellation")
	}
	if retired {
		resumeRemoteSessionID = ""
		// A fresh connection has no bound permission Session until setup finishes.
		run.mu.Lock()
		run.remoteSessionID = ""
		run.mu.Unlock()
	}
	// Startup notifications belong to the new connection. Drop the old
	// catalog before merging the new response and its early notifications.
	run.mu.Lock()
	run.commands, run.configOptions = nil, nil
	run.legacyMode, run.legacyModeOptions = "", nil
	run.mode, run.modeOptions = "", nil
	run.mu.Unlock()
	acpClient, remoteSessionID, state, err := m.startClient(withDraftPermissionHandler(ctx, run.draftPermissionHandler), cwd, cfg, resumeRemoteSessionID,
		func(env client.UpdateEnvelope) {
			run.handleConnectionUpdate(generation, m.clock, env)
		},
		func(ctx context.Context, in client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
			return run.permissionHandler(ctx, in)
		},
	)
	if err != nil {
		return false, err
	}
	if !m.isActiveControllerRun(run) {
		_ = acpClient.Close(context.WithoutCancel(ctx))
		return false, fmt.Errorf("internal/acpagentbridge/controller: controller run is no longer active")
	}
	fresh := retired || (previousRemoteSessionID != "" && !strings.EqualFold(strings.TrimSpace(remoteSessionID), previousRemoteSessionID))
	if fresh {
		contextSyncSeq = 0
		run.mu.Lock()
		run.context = session.ContextTransfer{}
		run.contextPending = false
		run.contextFresh = false
		run.contextSyncSeq = 0
		run.mu.Unlock()
	}
	run.applyStartupStateLocked(acpClient, remoteSessionID, state, contextSyncSeq)
	if err := run.reapplyControllerRemoteConfig(ctx, desired, m.clock); err != nil {
		_ = acpClient.Close(context.WithoutCancel(ctx))
		return fresh, fmt.Errorf("reapply controller config: %w", err)
	}
	run.mu.Lock()
	run.reconnectConfig = nil
	run.mu.Unlock()
	return fresh, nil
}

func (m *Manager) isActiveControllerRun(run *controllerRun) bool {
	if m == nil || run == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.controllers[strings.TrimSpace(run.parentSessionID)] == run
}

func (m *Manager) shutdownControllerRun(ctx context.Context, run *controllerRun, closeRemote bool) {
	if run == nil {
		return
	}
	run.closeTurnAdmission()
	run.reconnectMu.Lock()
	defer run.reconnectMu.Unlock()
	m.shutdownControllerRunLocked(ctx, run, closeRemote)
}

func (m *Manager) shutdownControllerRunLocked(ctx context.Context, run *controllerRun, closeRemote bool) {
	if run == nil {
		return
	}
	run.mu.Lock()
	acpClient := run.client
	remoteSessionID := strings.TrimSpace(run.remoteSessionID)
	supportsClose := run.supportsClose
	run.client = nil
	run.mu.Unlock()
	if acpClient == nil {
		return
	}
	if closeRemote && remoteSessionID != "" && supportsClose {
		_ = acpClient.CloseSession(ctx, remoteSessionID)
	}
	_ = acpcleanup.CloseClient(ctx, acpClient)
}

type controllerReconnectConfig struct {
	model           string
	reasoningEffort string
	mode            string
	options         []controllerReconnectOption
}

type controllerReconnectOption struct {
	id, kind, value string
}

func controllerReconnectConfigFromState(options []ControllerConfigOption, models *client.SessionModelState, mode string) controllerReconnectConfig {
	model := currentModelFromConfigOptions(options)
	var effort string
	if effortOption, ok := pickEffortConfigOption(options); ok && effortOption != nil {
		effort = strings.TrimSpace(effortOption.CurrentValue)
	}
	if modelFromState, effortFromState, ok := splitACPCurrentModelEffort(models); ok {
		if strings.TrimSpace(model) == "" {
			model = modelFromState
		}
		if strings.TrimSpace(effort) == "" {
			effort = effortFromState
		}
	}
	modeFromConfig := currentModeFromConfigOptions(options)
	if modeFromConfig != "" {
		mode = modeFromConfig
	}
	modelOption, _ := pickModelConfigOption(options)
	effortOption, _ := pickEffortConfigOption(options)
	modeOption, _ := pickModeConfigOption(options)
	var other []controllerReconnectOption
	for _, option := range options {
		if (modelOption != nil && option.ID == modelOption.ID) ||
			(effortOption != nil && option.ID == effortOption.ID) ||
			(modeOption != nil && option.ID == modeOption.ID) {
			continue
		}
		if option.ID != "" && option.CurrentValue != "" && (option.Type == "select" || option.Type == "boolean") {
			other = append(other, controllerReconnectOption{id: option.ID, kind: option.Type, value: option.CurrentValue})
		}
	}
	return controllerReconnectConfig{
		model:           strings.TrimSpace(model),
		reasoningEffort: strings.TrimSpace(effort),
		mode:            strings.TrimSpace(mode),
		options:         other,
	}
}

func (r *controllerRun) reapplyControllerRemoteConfig(ctx context.Context, desired controllerReconnectConfig, clock func() time.Time) error {
	r.mu.Lock()
	remote := controllerReconnectConfigFromState(r.configOptions, r.models, r.mode)
	r.mu.Unlock()
	if (desired.model != "" && !strings.EqualFold(desired.model, remote.model)) ||
		(desired.reasoningEffort != "" && !strings.EqualFold(desired.reasoningEffort, remote.reasoningEffort)) {
		if _, err := r.setControllerModel(ctx, SetControllerModelRequest{
			SessionRef:      session.SessionRef{SessionID: strings.TrimSpace(r.parentSessionID)},
			Model:           desired.model,
			ReasoningEffort: desired.reasoningEffort,
		}, clock); err != nil {
			return err
		}
	}
	r.mu.Lock()
	currentMode, modeConfigurable := r.mode, len(r.modeOptions) > 0
	r.mu.Unlock()
	if desired.mode != "" && modeConfigurable && !strings.EqualFold(desired.mode, currentMode) {
		if _, err := r.setControllerMode(ctx, SetControllerModeRequest{
			SessionRef: session.SessionRef{SessionID: strings.TrimSpace(r.parentSessionID)},
			Mode:       desired.mode,
		}, clock); err != nil {
			return err
		}
	}
	for _, option := range desired.options {
		r.mu.Lock()
		current := controllerOptionByID(r.configOptions, option.id)
		r.mu.Unlock()
		if current.Type != option.kind || current.CurrentValue == option.value ||
			(current.Type == "select" && !slices.ContainsFunc(current.Options, func(choice ControllerConfigChoice) bool {
				return choice.Value == option.value
			})) {
			continue
		}
		if _, err := r.setControllerOption(ctx, SetControllerModeRequest{
			SessionRef: session.SessionRef{SessionID: r.parentSessionID},
			ConfigID:   option.id,
			Value:      option.value,
		}, clock); err != nil {
			return err
		}
	}
	return nil
}

func (r *controllerRun) promptParts(ctx context.Context, prompt []json.RawMessage, guard func(context.Context) (func(), error), accept func() error, exactRemote string) (client.PromptResponse, error) {
	if r == nil {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: controller run is unavailable")
	}
	r.mu.Lock()
	acpClient := r.client
	remoteSessionID := strings.TrimSpace(r.remoteSessionID)
	agentID := firstNonEmpty(r.agent, r.cfg.Name)
	configured := controlagents.NormalizeAuthentication(r.cfg.Authentication)
	methods := controlagents.CloneAuthenticationMethods(r.authenticationMethods)
	var announced bool
	if exactRemote != "" && len(prompt) > 0 {
		var input client.TextContent
		if json.Unmarshal(prompt[0], &input) == nil {
			fields := strings.Fields(input.Text)
			if len(fields) > 0 {
				announced = slices.ContainsFunc(r.commands, func(item ControllerCommand) bool {
					return strings.EqualFold("/"+item.Name, fields[0])
				})
			}
		}
	}
	r.mu.Unlock()
	if exactRemote != "" {
		if acpClient == nil || remoteSessionID != exactRemote || !announced {
			return client.PromptResponse{}, errors.New("the active ACP Session no longer announces this command")
		}
		return acpClient.PromptPartsGuarded(ctx, remoteSessionID, prompt, nil, guard, accept)
	}
	if acpClient == nil {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: controller client is unavailable")
	}
	if remoteSessionID == "" {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: remote session id is unavailable")
	}
	var acceptedErr error
	response, err := authentication.RecoverConfiguredCall(
		ctx,
		acpClient,
		methods,
		agentID,
		configured,
		func(callCtx context.Context, activeClient *client.Client) (client.PromptResponse, error) {
			result, err := activeClient.PromptPartsGuarded(callCtx, remoteSessionID, prompt, nil, guard, accept)
			if result.Accepted {
				// A later settlement or admission-write error cannot be an
				// authentication rejection of the already admitted input.
				acceptedErr = err
				return result, nil
			}
			return result, err
		},
	)
	return response, errors.Join(err, acceptedErr)
}

func (r *participantRun) promptParts(ctx context.Context, prompt []json.RawMessage) (client.PromptResponse, error) {
	if r == nil {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: participant run is unavailable")
	}
	r.mu.Lock()
	acpClient := r.client
	remoteSessionID := strings.TrimSpace(r.remoteSessionID)
	agentID := strings.TrimSpace(r.agent)
	configured := controlagents.NormalizeAuthentication(r.authentication)
	methods := controlagents.CloneAuthenticationMethods(r.authenticationMethods)
	r.mu.Unlock()
	if acpClient == nil {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: participant client is unavailable")
	}
	if remoteSessionID == "" {
		return client.PromptResponse{}, fmt.Errorf("internal/acpagentbridge/controller: participant remote session id is unavailable")
	}
	return authentication.RecoverConfiguredCall(
		ctx,
		acpClient,
		methods,
		agentID,
		configured,
		func(callCtx context.Context, activeClient *client.Client) (client.PromptResponse, error) {
			return activeClient.PromptParts(callCtx, remoteSessionID, prompt, nil)
		},
	)
}

func isACPClientConnectionError(err error) bool {
	return client.IsConnectionError(err)
}

func (m *Manager) Attach(ctx context.Context, req controller.AttachRequest) (session.ParticipantBinding, error) {
	req = controller.NormalizeAttachRequest(req)
	if _, err := participantRequestSessionID(req.SessionRef, req.Session); err != nil {
		return session.ParticipantBinding{}, err
	}
	if strings.TrimSpace(req.Session.SessionID) == "" {
		return session.ParticipantBinding{}, fmt.Errorf("internal/acpagentbridge/controller: session id is required")
	}
	var retired *participantRun
	if id := strings.TrimSpace(req.Binding.ID); id != "" {
		key := participantKey(req.Session.SessionID, id)
		m.mu.RLock()
		run := m.participants[key]
		m.mu.RUnlock()
		if run != nil {
			live := run.bindingSnapshot()
			if expected := strings.TrimSpace(req.Binding.DelegationID); expected != "" && expected != strings.TrimSpace(live.DelegationID) {
				return session.ParticipantBinding{}, fmt.Errorf("internal/acpagentbridge/controller: participant %q delegation changed", id)
			}
			if expected := strings.TrimSpace(req.Binding.AttachmentGeneration); expected != "" && expected != strings.TrimSpace(live.AttachmentGeneration) {
				return session.ParticipantBinding{}, fmt.Errorf("internal/acpagentbridge/controller: participant %q attachment generation changed", id)
			}
			if !run.client.PromptRouteRetired() {
				return run.refreshBinding(req.Binding), nil
			}
			retired = run
		}
	}
	cfg, err := m.registry.Resolve(req.Agent)
	if err != nil {
		return session.ParticipantBinding{}, err
	}
	run, err := m.startParticipant(ctx, req.Session, cfg, req, retired)
	if err != nil {
		return session.ParticipantBinding{}, err
	}
	return run.bindingSnapshot(), nil
}

func (m *Manager) PromptParticipant(ctx context.Context, req controller.ParticipantPromptRequest) (controller.TurnHandle, error) {
	req = controller.NormalizeParticipantPromptRequest(req)
	if req.ParticipantID == "" {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant id is required")
	}
	sessionID, err := participantRequestSessionID(req.SessionRef, req.Session)
	if err != nil {
		return nil, err
	}
	if sessionID == "" {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: session id is required")
	}
	m.mu.RLock()
	run := m.participants[participantKey(sessionID, req.ParticipantID)]
	m.mu.RUnlock()
	if run == nil {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant %q not found", req.ParticipantID)
	}
	if contentPartsContainImage(req.ContentParts) && !run.supportsPromptImages() {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant %q does not support image prompts", req.ParticipantID)
	}
	prompt := buildPromptParts(req.Input, req.ContentParts)
	prompt = composeACPContextPrompt(prompt, req.Context)
	if len(prompt) == 0 {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant prompt is required")
	}
	turnCtx, cancel := context.WithCancel(ctx)
	handle := newTurnHandle(turnCtx, cancel, req.Observer)
	if err := run.beginPrompt(req, handle); err != nil {
		cancel()
		return nil, err
	}
	go func() {
		defer handle.finish()
		if _, err := run.promptParts(turnCtx, prompt); err != nil {
			run.finishPrompt(handle)
			handle.publishError(err)
			return
		}
		run.finishPrompt(handle)
	}()
	return handle, nil
}

func (m *Manager) Detach(ctx context.Context, req controller.DetachRequest) error {
	req = controller.NormalizeDetachRequest(req)
	if req.ParticipantID == "" {
		return nil
	}
	sessionID, err := participantRequestSessionID(req.SessionRef, req.Session)
	if err != nil {
		return err
	}
	if sessionID == "" {
		return fmt.Errorf("internal/acpagentbridge/controller: session id is required")
	}
	key := participantKey(sessionID, req.ParticipantID)
	m.mu.Lock()
	run := m.participants[key]
	if run != nil {
		binding := run.bindingSnapshot()
		delegationMatches := req.DelegationID == strings.TrimSpace(binding.DelegationID)
		generationMatches := req.AttachmentGeneration == strings.TrimSpace(binding.AttachmentGeneration)
		if delegationMatches && generationMatches {
			delete(m.participants, key)
		} else {
			run = nil
		}
	}
	m.mu.Unlock()
	if run != nil {
		run.closePromptAdmission()
		_ = run.closeClient(ctx)
	}
	return nil
}

func (m *Manager) startParticipant(
	ctx context.Context,
	parentSession session.Session,
	cfg subagent.AgentConfig,
	req controller.AttachRequest,
	retired *participantRun,
) (*participantRun, error) {
	var run *participantRun
	existing := session.CloneParticipantBinding(req.Binding)
	placement := sdkplacement.Normalize(req.Placement)
	if placement.Kind == "" {
		placement = existing.Placement
	}
	if err := sdkplacement.ValidateSealed(placement); err != nil {
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant placement is invalid: %w", err)
	}
	if placement.Kind == sdkplacement.KindAgent && !strings.EqualFold(strings.TrimSpace(placement.Agent), strings.TrimSpace(req.Agent)) {
		return nil, fmt.Errorf(
			"internal/acpagentbridge/controller: participant Agent %q does not match frozen placement Agent %q",
			strings.TrimSpace(req.Agent),
			placement.Agent,
		)
	}
	var err error
	cfg, err = m.participantSessionConfig(ctx, parentSession, cfg, placement)
	if err != nil {
		return nil, err
	}
	resumeRemoteSessionID := strings.TrimSpace(existing.SessionID)
	if retired != nil {
		resumeRemoteSessionID = ""
	}
	client, remoteSessionID, state, err := m.startClient(withDraftPermissionHandler(ctx, func(ctx context.Context, req v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
		return run.draftPermissionHandler(ctx, req)
	}), parentSession.CWD, cfg, resumeRemoteSessionID, func(env client.UpdateEnvelope) {
		if run != nil {
			run.handleUpdate(m.clock, env)
		}
	},
		func(ctx context.Context, req client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
			if run != nil {
				return run.permissionHandler(ctx, req)
			}
			return client.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
		},
	)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(existing.ID)
	if id == "" {
		id = m.nextID(firstNonEmpty(req.Agent, existing.AgentName, "participant"))
	}
	role := req.Role
	if role == "" {
		role = existing.Role
	}
	if role == "" {
		role = session.ParticipantRoleSidecar
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		label = strings.TrimSpace(existing.Label)
	}
	if label == "" {
		label = strings.TrimSpace(req.Agent)
	}
	agentName := firstNonEmpty(strings.TrimSpace(req.Agent), strings.TrimSpace(existing.AgentName), strings.TrimSpace(cfg.Name))
	attachedAt := existing.AttachedAt
	if attachedAt.IsZero() {
		attachedAt = m.clock()
	}
	contextSyncSeq := existing.ContextSyncSeq
	if retired != nil || (resumeRemoteSessionID != "" && !strings.EqualFold(strings.TrimSpace(remoteSessionID), resumeRemoteSessionID)) {
		contextSyncSeq = 0
	}
	attachmentGeneration, err := newParticipantAttachmentGeneration()
	if err != nil {
		if client != nil {
			_ = client.Close(context.WithoutCancel(ctx))
		}
		return nil, err
	}
	run = &participantRun{
		id:                    id,
		parentSessionID:       strings.TrimSpace(parentSession.SessionID),
		agent:                 agentName,
		client:                client,
		remoteSessionID:       remoteSessionID,
		authentication:        controlagents.NormalizeAuthentication(cfg.Authentication),
		authenticationMethods: controlagents.CloneAuthenticationMethods(state.authenticationMethods),
		supportsSteering:      state.supportsSteering,
		promptCapabilities:    state.promptCapabilities,
		binding: session.ParticipantBinding{
			ID:                   id,
			Kind:                 session.ParticipantKindACP,
			Role:                 role,
			AgentName:            agentName,
			Label:                label,
			Placement:            placement,
			SessionID:            remoteSessionID,
			Source:               firstNonEmpty(req.Source, existing.Source, "user_attach"),
			ParentTurnID:         strings.TrimSpace(existing.ParentTurnID),
			DelegationID:         strings.TrimSpace(existing.DelegationID),
			AttachmentGeneration: attachmentGeneration,
			ContextSyncSeq:       contextSyncSeq,
			AttachedAt:           attachedAt,
			ControllerRef:        firstNonEmpty(strings.TrimSpace(existing.ControllerRef), strings.TrimSpace(parentSession.Controller.EpochID)),
		},
	}
	key := participantKey(parentSession.SessionID, id)
	m.mu.Lock()
	if current := m.participants[key]; current != retired {
		m.mu.Unlock()
		_ = run.closeClient(ctx)
		if current != nil {
			currentBinding := current.bindingSnapshot()
			if strings.TrimSpace(currentBinding.DelegationID) == strings.TrimSpace(run.binding.DelegationID) &&
				strings.TrimSpace(currentBinding.AttachmentGeneration) == strings.TrimSpace(run.binding.AttachmentGeneration) {
				return current, nil
			}
		}
		return nil, fmt.Errorf("internal/acpagentbridge/controller: participant %q was changed concurrently", id)
	}
	m.participants[key] = run
	m.mu.Unlock()
	return run, nil
}

func (m *Manager) startACPClient(
	ctx context.Context,
	cwd string,
	cfg subagent.AgentConfig,
	resumeRemoteSessionID string,
	onUpdate func(client.UpdateEnvelope),
	onPermission func(context.Context, client.RequestPermissionRequest) (client.RequestPermissionResponse, error),
) (*client.Client, string, controllerClientState, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", controllerClientState{}, err
	}
	var loadMu sync.Mutex
	var loading bool
	var loadCommands *client.UpdateEnvelope
	loadTarget := strings.TrimSpace(resumeRemoteSessionID)
	acpClient, err := client.Start(context.WithoutCancel(ctx), client.Config{
		StableACP:       cfg.StableACP,
		HostedAdapterID: cfg.HostedAdapterID,
		ModelImageInput: cfg.PinnedModelImageInput(),
		MCPServers:      cfg.MCPServers, MCPGrant: cfg.MCPGrant,
		ConnectionID:     cfg.Name,
		EndpointResolver: m.endpointResolver,
		Command:          cfg.Command,
		Args:             append([]string(nil), cfg.Args...),
		Env:              maps.Clone(cfg.Env),
		WorkDir:          pickWorkDir(cfg.WorkDir, cwd),
		ClientInfo:       m.clientInfo,
		OnUpdate: func(update client.UpdateEnvelope) {
			loadMu.Lock()
			defer loadMu.Unlock()
			if loading {
				if _, ok := update.Update.(client.AvailableCommandsUpdate); ok && update.SessionID == loadTarget {
					loadCommands = &update
				}
				return
			}
			if onUpdate != nil {
				onUpdate(update)
			}
		},
		OnPermissionRequest: func(ctx context.Context, req client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
			return onPermission(ctx, req)
		},
		OnDraftPermissionRequest: func() draftPermissionHandler {
			handler, _ := ctx.Value(draftPermissionSetupKey{}).(draftPermissionHandler)
			return handler
		}(),
	})
	if err != nil {
		return nil, "", controllerClientState{}, err
	}
	initResp, err := acpClient.Initialize(ctx)
	if err != nil {
		_ = acpClient.Close(ctx)
		return nil, "", controllerClientState{}, err
	}
	supportsSteering, err := client.SupportsSessionSteering(initResp)
	if err != nil {
		closeErr := acpcleanup.CloseClient(ctx, acpClient)
		return nil, "", controllerClientState{}, errors.Join(
			fmt.Errorf("internal/acpagentbridge/controller: negotiate ACP steering capability: %w", err),
			closeErr,
		)
	}
	authenticationMethods := authentication.Methods(initResp)
	recovery := authentication.RecoveryConfig{
		Mode:           authentication.RecoveryConfigured,
		Client:         acpClient,
		Initialize:     initResp,
		Methods:        authenticationMethods,
		AgentID:        cfg.Name,
		Authentication: cfg.Authentication,
	}
	remoteSessionID := loadTarget
	canResume := acpSessionCapability(initResp, "resume")
	canLoad := initResp.AgentCapabilities.LoadSession
	if remoteSessionID != "" && (canResume || canLoad) {
		var recovered authentication.RecoveryResult[client.ResumeSessionResponse]
		var err error
		if canResume {
			recovered, err = authentication.ResumeSession(ctx, recovery, remoteSessionID, cwd, nil)
		} else {
			loadMu.Lock()
			loading = true
			loadMu.Unlock()
			loaded, loadErr := authentication.LoadSession(ctx, recovery, remoteSessionID, cwd)
			loadMu.Lock()
			if loadErr == nil && loadCommands != nil && onUpdate != nil {
				// The restored Session owns this catalog. Historical narrative
				// replay stays suppressed and failed loads discard their catalog.
				onUpdate(*loadCommands)
			}
			loading, loadCommands = false, nil
			loadMu.Unlock()
			err = loadErr
			recovered.Client = loaded.Client
			recovered.Value = client.ResumeSessionResponse(loaded.Value)
		}
		if err == nil {
			configured, configureErr := m.configureSession(ctx, recovered.Client, remoteSessionID, sessionconfig.State{
				ConfigOptions: recovered.Value.ConfigOptions,
				Models:        recovered.Value.Models,
			}, cfg)
			if configureErr != nil {
				_ = acpClient.Close(context.WithoutCancel(ctx))
				return nil, "", controllerClientState{}, configureErr
			}
			state := controllerClientState{
				configOptions:         controllerConfigOptionsFromACP(configured.ConfigOptions),
				models:                cloneACPSessionModelState(configured.Models),
				mode:                  currentModeID(recovered.Value.Modes),
				modeOptions:           controllerModesFromACP(recovered.Value.Modes),
				supportsClose:         acpSessionCapability(initResp, "close"),
				supportsSteering:      supportsSteering,
				authenticationMethods: controlagents.CloneAuthenticationMethods(authenticationMethods),
				promptCapabilities:    initResp.AgentCapabilities.PromptCapabilities,
			}
			if initResp.AgentInfo != nil {
				state.agentLabel = strings.TrimSpace(firstNonEmpty(initResp.AgentInfo.Title, initResp.AgentInfo.Name, initResp.AgentInfo.Version))
			}
			return acpClient, remoteSessionID, state, nil
		}
		if cfg.SessionSetupCurrent != nil || authentication.IsRecoveryError(err) {
			_ = acpClient.Close(context.WithoutCancel(ctx))
			return nil, "", controllerClientState{}, err
		}
		if ctx.Err() != nil {
			_ = acpClient.Close(ctx)
			return nil, "", controllerClientState{}, err
		}
	}
	if remoteSessionID != "" && cfg.SessionSetupCurrent != nil {
		_ = acpClient.Close(context.WithoutCancel(ctx))
		return nil, "", controllerClientState{}, errors.New("peer cannot restore the configured ACP Session")
	}
	recovered, err := authentication.OpenNewSession(ctx, recovery, cwd, nil)
	if err != nil {
		_ = acpClient.Close(ctx)
		return nil, "", controllerClientState{}, err
	}
	resp := recovered.Value
	configured, err := m.configureSession(ctx, acpClient, strings.TrimSpace(resp.SessionID), sessionconfig.State{
		ConfigOptions: resp.ConfigOptions,
		Models:        resp.Models,
	}, cfg)
	if err != nil {
		if acpSessionCapability(initResp, "close") {
			_ = acpcleanup.CloseSession(ctx, acpClient, strings.TrimSpace(resp.SessionID))
		}
		_ = acpcleanup.CloseClient(ctx, acpClient)
		return nil, "", controllerClientState{}, err
	}
	state := controllerClientState{
		configOptions:         controllerConfigOptionsFromACP(configured.ConfigOptions),
		models:                cloneACPSessionModelState(configured.Models),
		mode:                  currentModeID(resp.Modes),
		modeOptions:           controllerModesFromACP(resp.Modes),
		supportsClose:         acpSessionCapability(initResp, "close"),
		supportsSteering:      supportsSteering,
		authenticationMethods: controlagents.CloneAuthenticationMethods(authenticationMethods),
		promptCapabilities:    initResp.AgentCapabilities.PromptCapabilities,
	}
	if initResp.AgentInfo != nil {
		state.agentLabel = strings.TrimSpace(firstNonEmpty(initResp.AgentInfo.Title, initResp.AgentInfo.Name, initResp.AgentInfo.Version))
	}
	return acpClient, strings.TrimSpace(resp.SessionID), state, nil
}

func reusableControllerRemoteSessionID(sess session.Session, agentName string) string {
	binding := session.CloneControllerBinding(sess.Controller)
	if binding.Kind != session.ControllerKindACP {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(binding.AgentName), strings.TrimSpace(agentName)) {
		return ""
	}
	return strings.TrimSpace(binding.RemoteSessionID)
}

func acpSessionCapability(resp client.InitializeResponse, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if resp.AgentCapabilities.SessionCapabilities == nil {
		return false
	}
	_, ok := resp.AgentCapabilities.SessionCapabilities[name]
	return ok
}

func translateApprovalRequest(
	agent string,
	mode string,
	req client.RequestPermissionRequest,
) (controller.ApprovalRequest, error) {
	wire, err := acpingress.PermissionRequest(req)
	if err != nil {
		return controller.ApprovalRequest{
			EndpointSessionID: string(req.SessionId)}, err
	}
	approval, err := acppermission.DecodePermissionRequest(wire)
	if err != nil {
		return controller.ApprovalRequest{
			EndpointSessionID: string(req.SessionId)}, err
	}
	options := make([]controller.ApprovalOption, 0, len(approval.Options))
	for _, item := range approval.Options {
		options = append(options, controller.ApprovalOption{
			ID:   strings.TrimSpace(item.ID),
			Name: strings.TrimSpace(item.Name),
			Kind: strings.TrimSpace(item.Kind),
		})
	}
	toolName := approval.ToolCall.Name
	if req.ToolCall.Name == nil && (toolName == strings.TrimSpace(approval.ToolCall.Title) || toolName == strings.TrimSpace(approval.ToolCall.Kind)) {
		toolName = acputil.ToolCallName(req.ToolCall)
	}
	return controller.ApprovalRequest{
		EndpointSessionID: string(req.SessionId),
		Agent:             strings.TrimSpace(agent),
		Mode:              strings.TrimSpace(mode),
		ToolCall: controller.ApprovalToolCall{
			ID:          strings.TrimSpace(approval.ToolCall.ID),
			Name:        toolName,
			NamePresent: approval.ToolCall.NamePresent,
			Kind:        strings.TrimSpace(approval.ToolCall.Kind),
			Title:       strings.TrimSpace(approval.ToolCall.Title),
			Status:      strings.TrimSpace(approval.ToolCall.Status),
			RawInput:    session.CloneState(approval.ToolCall.RawInput),
			RawOutput:   session.CloneState(approval.ToolCall.RawOutput),
			Content:     session.CloneProtocolToolCallContent(approval.ToolCall.Content),
		},
		Options: options,
	}, nil
}

func controllerBinding(agent string, source string, epochID string, placement sdkplacement.Placement, now time.Time) session.ControllerBinding {
	return session.ControllerBinding{
		Kind:         session.ControllerKindACP,
		ControllerID: strings.TrimSpace(agent),
		AgentName:    strings.TrimSpace(agent),
		Label:        strings.TrimSpace(agent),
		Placement:    sdkplacement.Normalize(placement),
		EpochID:      strings.TrimSpace(epochID),
		AttachedAt:   now,
		Source:       firstNonEmpty(source, "handoff"),
	}
}

func (r *controllerRun) consumeContext() (session.ContextTransfer, uint64, bool) {
	if r == nil {
		return session.ContextTransfer{}, 0, false
	}
	r.mu.Lock()
	contextTransfer := session.CloneContextTransfer(r.context)
	contextSyncSeq := r.contextSyncSeq
	pending := r.contextPending
	fresh := r.contextFresh
	if pending {
		r.context = session.ContextTransfer{}
		r.contextPending = false
		r.contextFresh = false
		r.contextSyncSeq = 0
	}
	r.mu.Unlock()
	if !pending {
		return session.ContextTransfer{}, 0, false
	}
	return contextTransfer, contextSyncSeq, fresh
}

func selectControllerTurnContext(
	activation session.ContextTransfer,
	activationSyncSeq uint64,
	activationFresh bool,
	turn session.ContextTransfer,
	freshTurn session.ContextTransfer,
	turnSyncSeq uint64,
) (session.ContextTransfer, uint64, bool) {
	activation = session.CloneContextTransfer(activation)
	turn = session.CloneContextTransfer(turn)
	freshTurn = session.CloneContextTransfer(freshTurn)
	if session.ContextTransferEmpty(activation) {
		return turn, turnSyncSeq, false
	}
	if activationFresh {
		// A fresh remote has no durable baseline. While its full bootstrap is
		// pending, replace it only with the Runtime's newer full route; an
		// incremental route is relative to the old remote's checkpoint and
		// cannot safely supersede the bootstrap.
		if !session.ContextTransferEmpty(freshTurn) && turnSyncSeq >= activationSyncSeq {
			return freshTurn, turnSyncSeq, true
		}
		return activation, activationSyncSeq, true
	}
	if !session.ContextTransferEmpty(turn) && turnSyncSeq >= activationSyncSeq {
		// Runtime routes the Turn from the still-durable delivered checkpoint,
		// so this offset already contains the unsent activation offset. Prefer
		// it instead of duplicating the same history in the first prompt.
		return turn, turnSyncSeq, false
	}
	return session.MergeContextTransfers(activation, turn), max(activationSyncSeq, turnSyncSeq), false
}

const currentRequestMarker = `<caelis_current_request>`

func composeACPContextPrompt(prompt []json.RawMessage, contextTransfer session.ContextTransfer) []json.RawMessage {
	background := session.RenderContextTransferBackground(contextTransfer)
	if background == "" || len(prompt) == 0 {
		return prompt
	}
	backgroundRaw, _ := json.Marshal(client.TextContent{
		Type: "text",
		Text: background,
	})
	currentRaw, _ := json.Marshal(client.TextContent{
		Type: "text",
		Text: currentRequestMarker,
	})
	out := make([]json.RawMessage, 0, len(prompt)+2)
	out = append(out, backgroundRaw, currentRaw)
	out = append(out, prompt...)
	return out
}

func (r *controllerRun) handleUpdate(clock func() time.Time, env client.UpdateEnvelope) {
	r.handleConnectionUpdate(0, clock, env)
}

func (r *controllerRun) handleConnectionUpdate(generation uint64, clock func() time.Time, env client.UpdateEnvelope) {
	if r == nil {
		return
	}
	env.Update = acputil.StripTerminalConsoleFenceUpdate(env.Update)
	env.Update = normalizeACPToolDisplayUpdate(env.Update)
	r.mu.Lock()
	if generation != r.updateGeneration {
		r.mu.Unlock()
		return
	}
	r.applySessionUpdateLocked(clock, env.Update)
	if r.turnID == "" {
		r.mu.Unlock()
		return
	}
	turnID := r.turnID
	stream := r.turnStream
	handle := r.handle
	binding := session.CloneControllerBinding(r.binding)
	binding.Placement.Model = firstNonEmpty(r.controllerStatusLocked(r.turnSession.SessionRef).Model, binding.Placement.Model)
	event := normalizeACPUpdateEvent(clock, binding, r.remoteSessionID, turnID, env.Update)
	acpEnv := acpEnvelopeFromUpdate(env, event, nil)
	if event == nil && acpEnv == nil {
		r.mu.Unlock()
		return
	}
	r.updatedAt = clock()
	if stream && handle != nil {
		if r.steeringActive {
			r.steeringUpdates = append(r.steeringUpdates, turnHandleEvent{event: acpbridge.SourceEvent{
				Canonical: session.CloneEvent(event),
				ACP:       acpbridge.CloneEnvelopePtr(acpEnv),
			}})
		} else {
			// Publish while holding r.mu so steering activation and its barrier
			// linearize with this update.
			handle.publishSourceEvent(event, acpEnv)
		}
	}
	r.mu.Unlock()
}

func (r *controllerRun) applySessionUpdateLocked(clock func() time.Time, update client.Update) {
	if r == nil {
		return
	}
	switch typed := update.(type) {
	case client.AvailableCommandsUpdate:
		r.commands = controllerCommandsFromACP(typed.AvailableCommands)
	case client.ConfigOptionUpdate:
		r.configUpdates++
		r.replaceConfigOptionsLocked(controllerConfigOptionsFromACP(typed.ConfigOptions))
	case client.CurrentModeUpdate:
		r.legacyMode = strings.TrimSpace(string(typed.CurrentModeId))
		r.mode = firstNonEmpty(currentModeFromConfigOptions(r.configOptions), r.legacyMode)
	case client.SessionInfoUpdate:
		if typed.TitlePresent {
			r.remoteTitle = ""
			if typed.Title != nil {
				r.remoteTitle = strings.TrimSpace(*typed.Title)
			}
		}
		if typed.UpdatedAtPresent {
			if typed.UpdatedAt == nil {
				r.updatedAt = time.Time{}
				return
			}
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*typed.UpdatedAt)); err == nil {
				r.updatedAt = parsed
			}
		}
		return
	default:
		return
	}
	if clock != nil {
		r.updatedAt = clock()
	} else {
		r.updatedAt = time.Now()
	}
}

func (r *controllerRun) controllerStatusLocked(ref session.SessionRef) ControllerStatus {
	if r == nil {
		return ControllerStatus{}
	}
	status := ControllerStatus{
		EpochID:         r.binding.EpochID,
		SessionRef:      session.NormalizeSessionRef(ref),
		Agent:           strings.TrimSpace(r.agent),
		RemoteSessionID: strings.TrimSpace(r.remoteSessionID),
		RemoteTitle:     strings.TrimSpace(r.remoteTitle),
		UpdatedAt:       r.updatedAt,
	}
	if r.reconnectConfig != nil {
		return status
	}
	modelOption, _ := pickModelConfigOption(r.configOptions)
	effortOption, _ := pickEffortConfigOption(r.configOptions)
	_, standardMode := pickModeConfigOption(r.configOptions)
	status.SupportsSteering = r.supportsSteering
	status.Commands = cloneControllerCommands(r.commands)
	status.ConfigOptions = cloneControllerConfigOptions(r.configOptions)
	status.Mode = strings.TrimSpace(r.mode)
	status.LegacyMode = !standardMode
	status.ModeOptions = cloneControllerModes(r.modeOptions)
	if modelOption != nil {
		status.Model = strings.TrimSpace(modelOption.CurrentValue)
		status.ModelOptions = cloneControllerConfigChoices(modelOption.Options)
	}
	if effortOption != nil {
		status.ReasoningEffort = strings.TrimSpace(effortOption.CurrentValue)
		status.EffortOptions = cloneControllerConfigChoices(effortOption.Options)
	}
	status.EffortOptionsByModel = controllerEffortChoicesByModelFromModels(r.models)
	if testModel, effort, ok := splitACPCurrentModelEffort(r.models); ok {
		if status.Model == "" {
			status.Model = testModel
		}
		if status.ReasoningEffort == "" && strings.EqualFold(strings.TrimSpace(status.Model), testModel) {
			status.ReasoningEffort = effort
		}
	}
	if len(status.EffortOptions) == 0 {
		status.EffortOptions = controllerEffortChoicesFromMap(status.EffortOptionsByModel, status.Model)
	}
	return status
}

func (r *controllerRun) setControllerModel(ctx context.Context, req SetControllerModelRequest, clock func() time.Time) (ControllerStatus, error) {
	if r == nil {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller run is unavailable")
	}
	testModel := strings.TrimSpace(req.Model)
	effort := strings.TrimSpace(req.ReasoningEffort)
	if testModel == "" && effort == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: model or reasoning effort is required")
	}
	r.mu.Lock()
	acpClient := r.client
	remoteSessionID := strings.TrimSpace(r.remoteSessionID)
	configOptions := cloneControllerConfigOptions(r.configOptions)
	models := cloneACPSessionModelState(r.models)
	r.mu.Unlock()
	if acpClient == nil || remoteSessionID == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: active controller client is unavailable")
	}
	effectStarted := false
	effectError := func(err error) error {
		if err == nil || !effectStarted {
			return err
		}
		return &ConfigurationEffectError{Err: err}
	}

	if testModel != "" {
		modelOption, hasModelOption := pickModelConfigOption(configOptions)
		if !hasModelOption || modelOption == nil {
			return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller does not declare a model config option")
		}
		choice, ok := matchControllerConfigChoice(modelOption.Options, testModel)
		if !ok {
			return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: model %q is not declared by the controller", testModel)
		}
		effectStarted = true
		resp, err := acpClient.SetConfigOption(ctx, remoteSessionID, modelOption.ID, choice.Value)
		if err != nil {
			return ControllerStatus{}, effectError(err)
		}
		configOptions, err = validatedControllerConfigResponse(resp, modelOption.ID, choice.Value)
		if err != nil {
			return ControllerStatus{}, effectError(err)
		}
	}
	if effort != "" {
		effortOption, hasEffortOption := pickEffortConfigOption(configOptions)
		if hasEffortOption && effortOption != nil {
			choice, ok := matchControllerConfigChoice(effortOption.Options, effort)
			if !ok {
				return ControllerStatus{}, effectError(fmt.Errorf("internal/acpagentbridge/controller: reasoning effort %q is not declared by the controller", effort))
			}
			effectStarted = true
			resp, err := acpClient.SetConfigOption(ctx, remoteSessionID, effortOption.ID, choice.Value)
			if err != nil {
				return ControllerStatus{}, effectError(err)
			}
			configOptions, err = validatedControllerConfigResponse(resp, effortOption.ID, choice.Value)
			if err != nil {
				return ControllerStatus{}, effectError(err)
			}
		} else {
			modelForEffort := firstNonEmpty(testModel, currentModelFromConfigOptions(configOptions))
			modelID, ok := matchACPModelIDForEffort(models, modelForEffort, effort)
			if !ok {
				return ControllerStatus{}, effectError(fmt.Errorf("internal/acpagentbridge/controller: reasoning effort %q is not declared by the controller", effort))
			}
			effectStarted = true
			if err := acpClient.SetModel(ctx, remoteSessionID, modelID); err != nil {
				return ControllerStatus{}, effectError(err)
			}
			modelBase, _, ok := splitACPCurrentModelEffort(&client.SessionModelState{CurrentModelID: modelID})
			if !ok {
				modelBase = modelForEffort
			}
			models = withACPCurrentModelID(models, modelID)
			configOptions = setControllerConfigCurrentValue(configOptions, modelBase)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.replaceConfigOptionsLocked(configOptions)
	r.models = cloneACPSessionModelState(models)
	if clock != nil {
		r.updatedAt = clock()
	} else {
		r.updatedAt = time.Now()
	}
	return r.controllerStatusLocked(req.SessionRef), nil
}

func (r *controllerRun) setControllerMode(ctx context.Context, req SetControllerModeRequest, clock func() time.Time) (ControllerStatus, error) {
	if r == nil {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller run is unavailable")
	}
	if req.ConfigID != "" {
		return r.setControllerOption(ctx, req, clock)
	}
	requested := strings.TrimSpace(req.Mode)
	if requested == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: mode is required")
	}
	r.mu.Lock()
	client := r.client
	remoteSessionID := strings.TrimSpace(r.remoteSessionID)
	configOptions := cloneControllerConfigOptions(r.configOptions)
	modeOptions := cloneControllerModes(r.modeOptions)
	r.mu.Unlock()
	if client == nil || remoteSessionID == "" {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: active controller client is unavailable")
	}
	if modeOption, hasModeOption := pickModeConfigOption(configOptions); hasModeOption && modeOption != nil && len(modeOption.Options) > 0 {
		choice, ok := matchControllerConfigChoice(modeOption.Options, requested)
		if !ok {
			return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: mode %q is not declared by the controller", requested)
		}
		req.ConfigID, req.Value = modeOption.ID, choice.Value
		return r.setControllerOption(ctx, req, clock)
	}
	if len(modeOptions) == 0 {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: controller does not declare session modes")
	}
	choice, ok := matchControllerMode(modeOptions, requested)
	if !ok {
		return ControllerStatus{}, fmt.Errorf("internal/acpagentbridge/controller: mode %q is not declared by the controller", requested)
	}
	if err := client.SetMode(ctx, remoteSessionID, strings.TrimSpace(choice.ID)); err != nil {
		return ControllerStatus{}, &ConfigurationEffectError{Err: err}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.legacyMode = strings.TrimSpace(choice.ID)
	r.mode = firstNonEmpty(currentModeFromConfigOptions(r.configOptions), r.legacyMode)
	if clock != nil {
		r.updatedAt = clock()
	} else {
		r.updatedAt = time.Now()
	}
	return r.controllerStatusLocked(req.SessionRef), nil
}

func validatedControllerConfigResponse(resp client.SetSessionConfigOptionResponse, configID string, value string) ([]ControllerConfigOption, error) {
	options := controllerConfigOptionsFromACP(resp.ConfigOptions)
	for _, option := range options {
		if !strings.EqualFold(strings.TrimSpace(option.ID), strings.TrimSpace(configID)) {
			continue
		}
		if strings.TrimSpace(option.CurrentValue) != strings.TrimSpace(value) {
			return nil, fmt.Errorf("internal/acpagentbridge/controller: ACP response reported current value %q for config option %q, want %q", option.CurrentValue, configID, value)
		}
		if _, ok := matchControllerConfigChoice(option.Options, value); !ok {
			return nil, fmt.Errorf("internal/acpagentbridge/controller: ACP response no longer advertises current value %q for config option %q", value, configID)
		}
		return options, nil
	}
	return nil, fmt.Errorf("internal/acpagentbridge/controller: ACP response omitted updated config option %q", configID)
}

func (r *participantRun) refreshBinding(binding session.ParticipantBinding) session.ParticipantBinding {
	if r == nil {
		return session.ParticipantBinding{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if binding.ContextSyncSeq > r.binding.ContextSyncSeq {
		r.binding.ContextSyncSeq = binding.ContextSyncSeq
	}
	if label := strings.TrimSpace(binding.Label); label != "" {
		r.binding.Label = label
	}
	if agentName := strings.TrimSpace(binding.AgentName); agentName != "" {
		r.binding.AgentName = agentName
		r.agent = agentName
	}
	if source := strings.TrimSpace(binding.Source); source != "" {
		r.binding.Source = source
	}
	if controllerRef := strings.TrimSpace(binding.ControllerRef); controllerRef != "" {
		r.binding.ControllerRef = controllerRef
	}
	return session.CloneParticipantBinding(r.binding)
}

func (r *participantRun) bindingSnapshot() session.ParticipantBinding {
	if r == nil {
		return session.ParticipantBinding{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return session.CloneParticipantBinding(r.binding)
}

func participantRequestSessionID(ref session.SessionRef, active session.Session) (string, error) {
	refID := strings.TrimSpace(ref.SessionID)
	activeID := strings.TrimSpace(active.SessionID)
	if refID != "" && activeID != "" && refID != activeID {
		return "", fmt.Errorf("internal/acpagentbridge/controller: contradictory session ids %q and %q", refID, activeID)
	}
	if refID != "" {
		return refID, nil
	}
	return activeID, nil
}

func participantKey(sessionID, participantID string) participantRunKey {
	return participantRunKey{
		sessionID:     strings.TrimSpace(sessionID),
		participantID: strings.TrimSpace(participantID),
	}
}

func newParticipantAttachmentGeneration() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("internal/acpagentbridge/controller: generate participant attachment generation: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func newControllerEpoch() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("internal/acpagentbridge/controller: generate controller epoch: %w", err)
	}
	return "controller-" + hex.EncodeToString(raw[:]), nil
}

func (r *participantRun) handleUpdate(clock func() time.Time, env client.UpdateEnvelope) {
	if r == nil {
		return
	}
	env.Update = acputil.StripTerminalConsoleFenceUpdate(env.Update)
	env.Update = normalizeACPToolDisplayUpdate(env.Update)
	r.mu.Lock()
	if r.turnID == "" {
		r.mu.Unlock()
		return
	}
	turnID := r.turnID
	stream := r.turnStream
	handle := r.handle
	event := normalizeACPUpdateEvent(clock, session.ControllerBinding{
		Kind:         session.ControllerKindACP,
		ControllerID: r.agent,
		AgentName:    r.agent,
		Label:        r.binding.Label,
		Placement:    r.binding.Placement,
		EpochID:      r.binding.ControllerRef,
	}, r.remoteSessionID, turnID, env.Update)
	if event != nil {
		applyACPParticipantEventScope(event, r.binding, r.agent)
	}
	acpEnv := acpEnvelopeFromUpdate(env, event, &acpEnvelopeParticipantScope{
		binding: r.binding,
		agent:   r.agent,
		turnID:  turnID,
	})
	if event == nil && acpEnv == nil {
		r.mu.Unlock()
		return
	}
	r.updatedAt = clock()
	if stream && handle != nil {
		if r.steeringActive {
			r.steeringUpdates = append(r.steeringUpdates, turnHandleEvent{event: acpbridge.SourceEvent{
				Canonical: session.CloneEvent(event),
				ACP:       acpbridge.CloneEnvelopePtr(acpEnv),
			}})
		} else {
			// Publish while holding r.mu so steering activation and its barrier
			// linearize with this update: it is either before the barrier or in
			// steeringUpdates, never racing into the queue after the barrier.
			handle.publishSourceEvent(event, acpEnv)
		}
	}
	r.mu.Unlock()
}

func applyACPParticipantEventScope(event *session.Event, binding session.ParticipantBinding, agent string) {
	if event == nil {
		return
	}
	participantID := strings.TrimSpace(binding.ID)
	event.Actor = session.ActorRef{Kind: session.ActorKindParticipant, ID: participantID, Name: strings.TrimSpace(firstNonEmpty(binding.Label, agent, participantID))}
	if event.Scope == nil {
		event.Scope = &session.EventScope{}
	}
	event.Scope.Source = "acp_participant"
	event.Scope.Executor = session.ParticipantExecutor(binding)
	event.Scope.Controller = session.ControllerRef{}
	event.Scope.Participant = session.ParticipantRef{
		ID:           participantID,
		Kind:         binding.Kind,
		Role:         binding.Role,
		DelegationID: binding.DelegationID,
	}
	if event.Meta == nil {
		event.Meta = map[string]any{}
	}
	if agent := strings.TrimSpace(agent); agent != "" {
		event.Meta["agent"] = agent
	}
	if label := strings.TrimSpace(binding.Label); label != "" {
		event.Meta["mention"] = label
		event.Meta["handle"] = strings.TrimPrefix(label, "@")
	}
	if profileID := strings.TrimSpace(binding.Placement.ProfileID); profileID != "" {
		event.Meta["profile_id"] = profileID
	}
	if effort := strings.TrimSpace(binding.Placement.ReasoningEffort); effort != "" {
		event.Meta["reasoning_effort"] = effort
	}
}

func (m *Manager) nextID(prefix string) string {
	n := m.counter.Add(1)
	return fmt.Sprintf("%s-%d", prefix, n)
}
