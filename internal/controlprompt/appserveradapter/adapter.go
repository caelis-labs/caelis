package appserveradapter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

// SessionClientAdapter is the presentation-facing AppServer client facade. It
// contains no Runtime or Stack handle; every semantic operation is routed
// through a focused typed client.
type SessionClientAdapter struct {
	turns             *appserver.SessionTurnClient
	participants      *appserver.ParticipantTurnClient
	participantClient appserver.ParticipantClient
	subagentInputs    appserver.SubagentInputClient
	sessionClient     appserver.SessionClient
	sessionInterrupt  sessionInterruptWrite
	statusClient      appserver.StatusClient
	configClient      appserver.ConfigurationClient
	agentClient       appserver.AgentClient
	completionClient  appserver.CompletionClient
	pluginClient      appserver.PluginClient
	surface           string
	preferredID       string
	// requireExistingSession forbids implicit Session creation. A surface that
	// must never allocate an ordinary workspace Session (the Bot TUI) sets it so
	// work-bearing submissions fail closed until an addressable Session exists.
	requireExistingSession bool

	sessionMu       sync.RWMutex
	sessionChangeMu sync.Mutex
	sessionID       string
	// workspace is the single workspace address Host reads use. It starts as the
	// surface's configured address and is replaced as a whole pair whenever a
	// Session reports its own workspace, so its key and CWD always describe the
	// same workspace.
	workspace session.WorkspaceRef

	activeMu      sync.Mutex
	active        *sessionClientTurn
	reconnect     *clientSessionReconnect
	starting      int
	admissionWait chan struct{}
	admissionErr  error
	nextAdmission uint64
	admissions    map[uint64]*turnAdmission

	acpPreparationMu sync.Mutex
	acpPreparations  map[string]controlagents.ACPPreparation
	acpPending       map[string]pendingACPPreparationObservation
}

// AppServerAdapterConfig binds one presentation facade to a Session address
// and the focused AppServer capabilities it may consume.
type AppServerAdapterConfig struct {
	SessionID          string
	PreferredSessionID string
	WorkspaceKey       string
	WorkspaceDir       string
	Surface            string
	Sessions           appserver.SessionClient
	Participants       appserver.ParticipantClient
	SubagentInputs     appserver.SubagentInputClient
	Status             appserver.StatusClient
	Configuration      appserver.ConfigurationClient
	Agents             appserver.AgentClient
	Completion         appserver.CompletionClient
	Plugins            appserver.PluginClient
	// RequireExistingSession rejects work-bearing submissions that have no
	// addressable Session instead of creating one. This is the enforcement
	// boundary; presentation-level guards are not sufficient on their own.
	RequireExistingSession bool
}

// NewAppServerAdapter composes the complete typed facade used by production
// presentation surfaces.
func NewAppServerAdapter(config AppServerAdapterConfig) (*SessionClientAdapter, error) {
	turns, err := appserver.NewSessionTurnClient(config.Sessions)
	if err != nil {
		return nil, err
	}
	participantTurns, err := appserver.NewParticipantTurnClient(config.Sessions, config.Participants)
	if err != nil {
		return nil, err
	}
	if config.Status == nil {
		return nil, errors.New("app/gatewayapp/controladapter: status client is required")
	}
	if config.Configuration == nil {
		return nil, errors.New("app/gatewayapp/controladapter: configuration client is required")
	}
	if config.Agents == nil {
		return nil, errors.New("app/gatewayapp/controladapter: Agent client is required")
	}
	if config.Completion == nil {
		return nil, errors.New("app/gatewayapp/controladapter: completion client is required")
	}
	if config.Plugins == nil {
		return nil, errors.New("app/gatewayapp/controladapter: plugin client is required")
	}
	return &SessionClientAdapter{
		turns: turns, participants: participantTurns, sessionClient: config.Sessions,
		participantClient: config.Participants, subagentInputs: config.SubagentInputs,
		statusClient: config.Status, configClient: config.Configuration,
		agentClient: config.Agents, completionClient: config.Completion, pluginClient: config.Plugins,
		surface:     strings.TrimSpace(config.Surface),
		preferredID: strings.TrimSpace(config.PreferredSessionID),
		sessionID:   strings.TrimSpace(config.SessionID),
		workspace: session.WorkspaceRef{
			Key: strings.TrimSpace(config.WorkspaceKey),
			CWD: strings.TrimSpace(config.WorkspaceDir),
		},
		requireExistingSession: config.RequireExistingSession,
		acpPreparations:        map[string]controlagents.ACPPreparation{},
		acpPending:             map[string]pendingACPPreparationObservation{},
	}, nil
}

func (a *SessionClientAdapter) Submit(
	ctx context.Context,
	submission controlprompt.Submission,
) (controlprompt.Turn, error) {
	if a == nil || a.turns == nil {
		return nil, errors.New("app/gatewayapp/controladapter: Session client adapter is unavailable")
	}
	rawInput := strings.TrimSpace(submission.Text)
	displayInput := strings.TrimSpace(submission.DisplayText)
	if displayInput == rawInput {
		displayInput = ""
	}
	activeSubmission := submission.Mode == controlprompt.SubmissionModeActiveTurn
	contentParts, err := ContentPartsFromSubmission(
		rawInput,
		submission.Attachments,
		a.WorkspaceDir(),
	)
	if err != nil {
		return nil, appserver.NewOutcomeError(appserver.OutcomeRejected, err)
	}
	if rawInput == "" && len(contentParts) == 0 {
		err := errors.New("app/gatewayapp/controladapter: prompt input is required")
		return nil, appserver.NewOutcomeError(appserver.OutcomeRejected, err)
	}
	if submission.ExpectedSessionID != "" && submission.ExpectedSessionID != a.clientSessionID() {
		return nil, errors.New("the selected Session changed before the command could be sent")
	}
	if activeSubmission {
		if submission.ExpectedControllerEpoch != "" {
			return nil, errors.New("wait for the current Turn to finish before sending an ACP command")
		}
		active := a.activeTurn()
		if active != nil {
			if err := active.steer(ctx, submission.Operation, rawInput, displayInput, contentParts); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if reconnect := a.activeReconnect(); reconnect != nil {
			if err := reconnect.steer(ctx, submission.Operation, rawInput, displayInput, contentParts); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return nil, appserver.NewOutcomeError(appserver.OutcomeRejected, noActiveTurnSubmissionError())
	}
	return a.startAdmittedTurn(ctx, a.ensureSessionForMainPrompt, func(startCtx context.Context, state appserver.SessionState) (appserver.TargetTurn, error) {
		if submission.ExpectedSessionID != "" && submission.ExpectedSessionID != state.SessionID {
			return nil, errors.New("the selected Session changed before the command could be sent")
		}
		return a.turns.Start(startCtx, appserver.SessionTurnStartRequest{
			Operation:               submission.Operation,
			SessionID:               state.SessionID,
			ExpectedControllerEpoch: submission.ExpectedControllerEpoch,
			Input:                   rawInput,
			DisplayInput:            displayInput,
			ContentParts:            contentParts,
		})
	})
}

const (
	interruptAdmissionGrace = 250 * time.Millisecond
	interruptCancelTimeout  = 5 * time.Second
)

func (a *SessionClientAdapter) Interrupt(ctx context.Context) error {
	return a.interruptSession(ctx, "")
}

// InterruptSession interrupts only the selected Session observed by the caller.
// A view switch cannot retarget an already queued keyboard interrupt.
func (a *SessionClientAdapter) InterruptSession(ctx context.Context, sessionID string) error {
	return a.interruptSession(ctx, strings.TrimSpace(sessionID))
}

func (a *SessionClientAdapter) interruptSession(ctx context.Context, sessionID string) error {
	if a == nil {
		return errors.New("app/gatewayapp/controladapter: Session client adapter is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selected := a.clientSessionID()
	if sessionID == "" {
		sessionID = selected
	}
	if sessionID == "" || sessionID != selected {
		return noActiveTurnSubmissionError()
	}
	a.activeMu.Lock()
	active := a.active
	reconnect := a.reconnect
	wait := a.admissionWait
	starting := a.starting
	matchingAdmission := false
	for _, admission := range a.admissions {
		if admission != nil && (sessionID == "" || admission.sessionID == sessionID) {
			matchingAdmission = true
			break
		}
	}
	a.activeMu.Unlock()
	if active != nil {
		if sessionID != "" && active.turn.SessionID() != sessionID {
			return noActiveTurnSubmissionError()
		}
		return a.interruptObservedSession(ctx, sessionID)
	}
	if reconnect != nil && reconnect.State().Run.Active {
		if sessionID != "" && reconnect.State().SessionID != sessionID {
			return noActiveTurnSubmissionError()
		}
		return a.interruptObservedSession(ctx, sessionID)
	}
	if starting == 0 || wait == nil || !matchingAdmission {
		return a.interruptObservedSession(ctx, sessionID)
	}
	admissionCtx, stopAdmission := context.WithTimeout(ctx, interruptAdmissionGrace)
	defer stopAdmission()
	select {
	case <-admissionCtx.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		cancelled := a.cancelTurnAdmissions(wait, sessionID)
		a.activeMu.Lock()
		active = a.active
		reconnect = a.reconnect
		currentWait := a.admissionWait
		admissionErr := a.admissionErr
		a.activeMu.Unlock()
		if active != nil {
			if sessionID != "" && active.turn.SessionID() != sessionID {
				return noActiveTurnSubmissionError()
			}
			return a.interruptObservedSession(ctx, sessionID)
		}
		if reconnect != nil && reconnect.State().Run.Active {
			if sessionID != "" && reconnect.State().SessionID != sessionID {
				return noActiveTurnSubmissionError()
			}
			return a.interruptObservedSession(ctx, sessionID)
		}
		// A completed cancellation is the successful interrupt outcome. Keep
		// independent failures and receipt-wrapped unknown outcomes visible.
		cancelledAdmission := cancelled && admissionErr == context.Canceled //nolint:errorlint // Wrapped receipt errors must remain visible.
		if currentWait != wait && admissionErr != nil && !cancelledAdmission {
			return errors.Join(admissionErr, a.interruptObservedSession(ctx, sessionID))
		}
		// The exact target was not admitted within the bounded grace period.
		// Cancelling the registered admission releases the Surface immediately;
		// startAdmittedTurn separately cancels any target that arrives late.
		return a.interruptObservedSession(ctx, sessionID)
	case <-wait:
	}
	a.activeMu.Lock()
	active = a.active
	reconnect = a.reconnect
	admissionErr := a.admissionErr
	a.activeMu.Unlock()
	if active != nil {
		if sessionID != "" && active.turn.SessionID() != sessionID {
			return noActiveTurnSubmissionError()
		}
		return a.interruptObservedSession(ctx, sessionID)
	}
	if reconnect != nil && reconnect.State().Run.Active {
		if sessionID != "" && reconnect.State().SessionID != sessionID {
			return noActiveTurnSubmissionError()
		}
		return a.interruptObservedSession(ctx, sessionID)
	}
	if admissionErr != nil {
		return errors.Join(admissionErr, a.interruptObservedSession(ctx, sessionID))
	}
	return a.interruptObservedSession(ctx, sessionID)
}

func cancelTurnWithTimeout(ctx context.Context, cancel func(context.Context, string) error) error {
	if cancel == nil {
		return noActiveTurnSubmissionError()
	}
	cancelCtx, stop := context.WithTimeout(ctx, interruptCancelTimeout)
	defer stop()
	result := make(chan error, 1)
	go func() {
		result <- cancel(cancelCtx, "tui interrupt")
	}()
	select {
	case err := <-result:
		return err
	case <-cancelCtx.Done():
		return cancelCtx.Err()
	}
}

type turnAdmissionResult struct {
	turn appserver.TargetTurn
	err  error
}

type turnAdmission struct {
	sessionID   string
	cancel      context.CancelFunc
	cancelled   bool
	interrupted bool
}

func (a *SessionClientAdapter) startAdmittedTurn(
	ctx context.Context,
	prepare func(context.Context) (appserver.SessionState, error),
	start func(context.Context, appserver.SessionState) (appserver.TargetTurn, error),
) (controlprompt.Turn, error) {
	if prepare == nil || start == nil {
		return nil, errors.New("app/gatewayapp/controladapter: turn admission is unavailable")
	}
	admissionID, admissionCtx := a.markTurnAdmission(ctx)
	resultCh := make(chan turnAdmissionResult, 1)
	go func() {
		state, err := prepare(admissionCtx)
		if err != nil {
			resultCh <- turnAdmissionResult{err: err}
			return
		}
		// Session creation can assign an address after registration. Bind the
		// resolved address before dispatching any work-bearing request.
		a.activeMu.Lock()
		admission := a.admissions[admissionID]
		ready := admission != nil && !admission.cancelled && admissionCtx.Err() == nil
		if ready {
			admission.sessionID = state.SessionID
		}
		a.activeMu.Unlock()
		if !ready {
			resultCh <- turnAdmissionResult{err: context.Canceled}
			return
		}
		turn, err := start(admissionCtx, state)
		resultCh <- turnAdmissionResult{turn: turn, err: err}
	}()
	var result turnAdmissionResult
	select {
	case result = <-resultCh:
	case <-admissionCtx.Done():
		interrupted := a.admissionInterrupted(admissionID) || errors.Is(context.Cause(admissionCtx), controlprompt.ErrUserInterrupt)
		a.finishTurnAdmission(admissionID, admissionCtx.Err())
		go cleanupLateAdmission(resultCh, interrupted)
		return nil, admissionCtx.Err()
	}
	turn, err := result.turn, result.err
	if err != nil {
		a.finishTurnAdmission(admissionID, err)
		return nil, err
	}
	if turn == nil {
		err = errors.New("app/gatewayapp/controladapter: turn admission returned no Turn")
		a.finishTurnAdmission(admissionID, err)
		return nil, err
	}
	wrapped := &sessionClientTurn{turn: turn}
	wrapped.onClose = func() { a.clearActiveTurn(wrapped) }
	if !a.setActiveTurnForAdmission(admissionID, admissionCtx, wrapped) {
		err = context.Canceled
		interrupted := a.admissionInterrupted(admissionID) || errors.Is(context.Cause(admissionCtx), controlprompt.ErrUserInterrupt)
		a.finishTurnAdmission(admissionID, err)
		go cleanupAdmittedTurn(turn, interrupted)
		return nil, err
	}
	a.finishTurnAdmission(admissionID, nil)
	return wrapped, nil
}

func (a *SessionClientAdapter) markTurnAdmission(parent context.Context) (uint64, context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	admissionCtx, cancel := context.WithCancel(parent)
	a.activeMu.Lock()
	defer a.activeMu.Unlock()
	a.nextAdmission++
	id := a.nextAdmission
	if a.admissions == nil {
		a.admissions = map[uint64]*turnAdmission{}
	}
	a.admissions[id] = &turnAdmission{sessionID: a.clientSessionID(), cancel: cancel}
	a.starting++
	if a.admissionWait == nil {
		a.admissionWait = make(chan struct{})
		a.admissionErr = nil
	}
	return id, admissionCtx
}

func (a *SessionClientAdapter) finishTurnAdmission(id uint64, err error) {
	if a == nil {
		return
	}
	a.activeMu.Lock()
	admission := a.admissions[id]
	delete(a.admissions, id)
	if err != nil {
		a.admissionErr = err
	}
	if a.starting > 0 {
		a.starting--
	}
	if a.starting == 0 && a.admissionWait != nil {
		close(a.admissionWait)
		a.admissionWait = nil
	}
	a.activeMu.Unlock()
	if admission != nil && admission.cancel != nil {
		admission.cancel()
	}
}

func (a *SessionClientAdapter) cancelTurnAdmissions(wait chan struct{}, sessionID string) bool {
	if a == nil {
		return false
	}
	a.activeMu.Lock()
	if wait != nil && a.admissionWait != wait {
		a.activeMu.Unlock()
		return false
	}
	cancels := make([]context.CancelFunc, 0, len(a.admissions))
	for _, admission := range a.admissions {
		if admission == nil || admission.cancelled || (sessionID != "" && admission.sessionID != sessionID) {
			continue
		}
		admission.cancelled = true
		admission.interrupted = wait != nil
		cancels = append(cancels, admission.cancel)
	}
	a.activeMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels) > 0
}

func (a *SessionClientAdapter) admissionInterrupted(id uint64) bool {
	a.activeMu.Lock()
	defer a.activeMu.Unlock()
	admission := a.admissions[id]
	return admission != nil && admission.interrupted
}

func cleanupLateAdmission(resultCh <-chan turnAdmissionResult, interrupted bool) {
	result := <-resultCh
	cleanupAdmittedTurn(result.turn, interrupted)
}

func cleanupAdmittedTurn(turn appserver.TargetTurn, interrupted bool) {
	if turn == nil {
		return
	}
	if interrupted {
		ctx, cancel := context.WithTimeout(context.Background(), interruptCancelTimeout)
		_ = turn.Cancel(ctx, "tui interrupt during admission")
		cancel()
	}
	_ = turn.Close()
}

// CanSubmitRunningPrompt reports whether this adapter currently holds a
// steerable exact Turn target. This local snapshot avoids a status round trip;
// the eventual Control Steer command still validates the target and outcome.
func (a *SessionClientAdapter) CanSubmitRunningPrompt() bool {
	return completeTurnTarget(a.RunningPromptTarget())
}

// RunningPromptTarget snapshots the destination before the TUI render yield.
func (a *SessionClientAdapter) RunningPromptTarget() appserver.TurnTarget {
	if a == nil {
		return appserver.TurnTarget{}
	}
	a.activeMu.Lock()
	defer a.activeMu.Unlock()
	if a.starting != 0 {
		return appserver.TurnTarget{}
	}
	if a.active != nil && a.active.turn != nil {
		if _, ok := a.active.turn.(appserver.SessionTurn); ok {
			return a.active.turn.Target()
		}
	}
	if a.reconnect != nil && a.reconnect.client != nil {
		if state := a.reconnect.State(); state.Run.Active {
			return reconnectTarget(state)
		}
	}
	return appserver.TurnTarget{}
}

func completeTurnTarget(target appserver.TurnTarget) bool {
	return strings.TrimSpace(target.HandleID) != "" &&
		strings.TrimSpace(target.RunID) != "" &&
		strings.TrimSpace(target.TurnID) != ""
}

func (a *SessionClientAdapter) activeTurn() *sessionClientTurn {
	if a == nil {
		return nil
	}
	a.activeMu.Lock()
	defer a.activeMu.Unlock()
	return a.active
}

func (a *SessionClientAdapter) setActiveTurn(turn *sessionClientTurn) {
	if a == nil {
		return
	}
	a.activeMu.Lock()
	previous := a.active
	a.active = turn
	a.activeMu.Unlock()
	if previous != nil && previous != turn {
		_ = previous.Close()
	}
}

func (a *SessionClientAdapter) setActiveTurnForAdmission(
	id uint64,
	ctx context.Context,
	turn *sessionClientTurn,
) bool {
	if a == nil || turn == nil {
		return false
	}
	a.activeMu.Lock()
	admission := a.admissions[id]
	if admission == nil || admission.cancelled || ctx.Err() != nil {
		a.activeMu.Unlock()
		return false
	}
	previous := a.active
	a.active = turn
	a.activeMu.Unlock()
	if previous != nil && previous != turn {
		_ = previous.Close()
	}
	return true
}

func (a *SessionClientAdapter) clearActiveTurn(turn *sessionClientTurn) {
	a.activeMu.Lock()
	if a.active == turn {
		a.active = nil
	}
	a.activeMu.Unlock()
}

func (a *SessionClientAdapter) activeReconnect() *clientSessionReconnect {
	if a == nil {
		return nil
	}
	a.activeMu.Lock()
	defer a.activeMu.Unlock()
	return a.reconnect
}

func (a *SessionClientAdapter) setActiveReconnect(reconnect *clientSessionReconnect) {
	a.activeMu.Lock()
	previous := a.active
	previousReconnect := a.reconnect
	a.active = nil
	a.reconnect = reconnect
	a.activeMu.Unlock()
	if previous != nil {
		_ = previous.Close()
	}
	if previousReconnect != nil && previousReconnect != reconnect {
		_ = previousReconnect.Close()
	}
}

func (a *SessionClientAdapter) clearActiveReconnect(reconnect *clientSessionReconnect) {
	a.activeMu.Lock()
	if a.reconnect == reconnect {
		a.reconnect = nil
	}
	a.activeMu.Unlock()
}

type sessionClientTurn struct {
	turn    appserver.TargetTurn
	onClose func()

	cancelMu        sync.Mutex
	cancelWait      chan struct{}
	cancelCommitted bool
	closeOnce       sync.Once
	closeErr        error
}

func (t *sessionClientTurn) steer(
	ctx context.Context, operation appserver.InputOperation,
	input string,
	displayInput string,
	contentParts []model.ContentPart,
) error {
	steerable, ok := t.turn.(appserver.SessionTurn)
	if !ok {
		return appserver.NewOutcomeError(appserver.OutcomeRejected, noActiveTurnSubmissionError())
	}
	if identified, ok := steerable.(interface {
		SteerWithOperation(context.Context, appserver.InputOperation, string, string, []model.ContentPart) error
	}); ok {
		return identified.SteerWithOperation(ctx, operation, input, displayInput, contentParts)
	}
	if operation.ID != "" {
		return appserver.NewOutcomeError(appserver.OutcomeRejected, errors.New("turn does not support identified input"))
	}
	return steerable.Steer(ctx, input, displayInput, contentParts)
}

func (t *sessionClientTurn) HandleID() string {
	if t == nil || t.turn == nil {
		return ""
	}
	return t.turn.Target().HandleID
}

func (t *sessionClientTurn) RunID() string {
	if t == nil || t.turn == nil {
		return ""
	}
	return t.turn.Target().RunID
}

func (t *sessionClientTurn) TurnID() string {
	if t == nil || t.turn == nil {
		return ""
	}
	return t.turn.Target().TurnID
}

func (t *sessionClientTurn) Events() <-chan eventstream.Envelope {
	if t == nil || t.turn == nil {
		return closedEnvelopeChannel()
	}
	return t.turn.Events()
}

func (t *sessionClientTurn) SubmitApproval(
	ctx context.Context,
	decision controlprompt.ApprovalDecision,
) error {
	if t == nil || t.turn == nil {
		return errors.New("app/gatewayapp/controladapter: Session Turn is unavailable")
	}
	return t.turn.ResolveApproval(ctx, appserver.ApprovalResolution{
		RequestID:  decision.RequestID,
		Outcome:    strings.TrimSpace(decision.Outcome),
		OptionID:   strings.TrimSpace(decision.OptionID),
		Approved:   decision.Approved,
		Reason:     strings.TrimSpace(decision.Reason),
		ReviewText: strings.TrimSpace(decision.ReviewText),
	})
}

func (t *sessionClientTurn) Cancel() {
	ctx, cancel := context.WithTimeout(context.Background(), interruptCancelTimeout)
	defer cancel()
	_ = t.cancel(ctx, "client interrupt")
}

func (t *sessionClientTurn) cancel(ctx context.Context, reason string) error {
	if t == nil || t.turn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		t.cancelMu.Lock()
		if t.cancelCommitted {
			t.cancelMu.Unlock()
			return nil
		}
		if wait := t.cancelWait; wait != nil {
			t.cancelMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wait:
			}
			continue
		}
		wait := make(chan struct{})
		t.cancelWait = wait
		t.cancelMu.Unlock()

		err := t.turn.Cancel(ctx, reason)

		t.cancelMu.Lock()
		if err == nil {
			t.cancelCommitted = true
		}
		t.cancelWait = nil
		close(wait)
		t.cancelMu.Unlock()
		return err
	}
}

func (t *sessionClientTurn) Close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		if t.turn != nil {
			t.closeErr = t.turn.Close()
		}
		if t.onClose != nil {
			t.onClose()
		}
	})
	return t.closeErr
}

func (t *sessionClientTurn) Err() error {
	if t == nil || t.turn == nil {
		return nil
	}
	return t.turn.Err()
}

func closedEnvelopeChannel() <-chan eventstream.Envelope {
	closed := make(chan eventstream.Envelope)
	close(closed)
	return closed
}

var _ controlprompt.RouterService = (*SessionClientAdapter)(nil)
var _ controlprompt.RunningPromptAdmissionProvider = (*SessionClientAdapter)(nil)
var _ controlprompt.Turn = (*sessionClientTurn)(nil)
