package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

// InputOperation binds a caller's stable identity and receipt observer to
// one input. A zero value asks Control to allocate the identity.
type InputOperation struct {
	ID string
	// ExpectedTarget fences a delayed steer against a Turn change.
	ExpectedTarget TurnTarget
	OnReceipt      func(CommandResult)
}

func (op InputOperation) id(kind string) string {
	if op.ID != "" {
		return op.ID
	}
	return newSessionTurnOperationID(kind)
}

// Observe reports admission separately from observation and durable echo.
func (op InputOperation) Observe(result CommandResult, err error) {
	if op.OnReceipt == nil {
		return
	}
	if result.OperationID != "" && result.OperationID != op.ID {
		return
	}
	result.OperationID = op.ID
	result.Outcome = commandReceiptOutcome(result, err)
	if commandOutcomeUnknown(result, err) || !result.Outcome.Valid() {
		result.Outcome = OutcomeUnknown
	}
	op.OnReceipt(result)
}

// SessionTurnStartRequest starts one main Turn after atomically attaching to
// the addressed Session feed. ContentParts carries provider-neutral prompt
// text and inline images; filesystem attachment resolution remains a Surface
// concern.
type SessionTurnStartRequest struct {
	Operation InputOperation
	// ExpectedControllerEpoch keeps a command on the controller that announced it.
	ExpectedControllerEpoch string
	SessionID               string
	Input                   string
	DisplayInput            string
	ContentParts            []model.ContentPart
}

// ApprovalResolution is the client-selected response for one permission
// Envelope. The SessionTurn supplies its own Session and Turn targets.
type ApprovalResolution struct {
	RequestID  eventstream.ApprovalRequestID
	Outcome    string
	OptionID   string
	Approved   bool
	Reason     string
	ReviewText string
}

// TargetTurn is one target-filtered main or participant Turn view. Closing the
// view detaches observation only; it does not cancel the Runtime Turn or
// durably close the Session.
type TargetTurn interface {
	SessionID() string
	Target() TurnTarget
	// Events is an intentionally unbuffered view for one consumer. Backpressure
	// parks only that consumer's spool reader; it cannot block Runtime
	// publication or sibling observers.
	Events() <-chan eventstream.Envelope
	ResolveApproval(context.Context, ApprovalResolution) error
	Cancel(context.Context, string) error
	Err() error
	Close() error
}

// SessionTurn is a TargetTurn that accepts additional conversation input on
// the same active execution. Main and participant Turns share the exact-target
// write contract while their Runtime backends decide how to inject it.
type SessionTurn interface {
	TargetTurn
	Steer(context.Context, string, string, []model.ContentPart) error
}

// SessionTurnStarter establishes one target-filtered main Turn view.
type SessionTurnStarter interface {
	Start(context.Context, SessionTurnStartRequest) (SessionTurn, error)
}

// SessionTurnClient owns the reconnect/feed splice and typed main-Turn writes
// shared by presentation clients. It deliberately depends only on
// SessionClient so in-process and transport clients retain identical
// semantics.
type SessionTurnClient struct {
	client SessionClient
}

// NewSessionTurnClient constructs the high-level main-Turn client.
func NewSessionTurnClient(client SessionClient) (*SessionTurnClient, error) {
	if client == nil {
		return nil, errors.New("controlclient: Session client is required")
	}
	return &SessionTurnClient{client: client}, nil
}

// Start registers a continuation from the inspected feed boundary before
// Prompt and returns only Envelopes belonging to the accepted target. This
// avoids replaying the historical prefix, closes the race where a fast Turn
// publishes before its caller begins observing, and prevents an older terminal
// from ending the new Turn.
func (c *SessionTurnClient) Start(
	ctx context.Context,
	request SessionTurnStartRequest,
) (SessionTurn, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("controlclient: Session turn client is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := strings.TrimSpace(request.SessionID)
	input := strings.TrimSpace(request.Input)
	displayInput := strings.TrimSpace(request.DisplayInput)
	if sessionID == "" {
		return nil, errors.New("controlclient: Session turn requires a Session ID")
	}
	if input == "" && len(request.ContentParts) == 0 {
		return nil, errors.New("controlclient: Session turn requires prompt input")
	}
	if displayInput == input {
		displayInput = ""
	}

	feedCtx, stopFeed, reconnected, err := openTargetObservation(ctx, c.client, sessionID)
	if err != nil {
		return nil, err
	}
	if expected := strings.TrimSpace(request.ExpectedControllerEpoch); expected != "" && expected != strings.TrimSpace(reconnected.State.Controller.EpochID) {
		stopFeed()
		_ = reconnected.Subscription.Close()
		return nil, errors.New("the ACP controller changed before the command could be sent")
	}
	var remoteSession string
	if request.ExpectedControllerEpoch != "" {
		remoteSession = reconnected.State.Controller.RemoteSessionID
		if reconnected.State.Controller.Kind != session.ControllerKindACP || remoteSession == "" {
			stopFeed()
			_ = reconnected.Subscription.Close()
			return nil, errors.New("the announcing ACP Session is unavailable")
		}
	}
	revision := reconnected.State.Revision
	result, err := c.client.Prompt(ctx, PromptRequest{
		WriteBase: WriteBase{
			OperationID:             request.Operation.id("prompt"),
			SessionID:               sessionID,
			ExpectedRevision:        &revision,
			ExpectedControllerEpoch: strings.TrimSpace(reconnected.State.Controller.EpochID),
		},
		ExpectedRemoteSessionID: remoteSession,
		Input:                   input,
		DisplayInput:            displayInput,
		ContentParts:            append([]model.ContentPart(nil), request.ContentParts...),
	})
	request.Operation.Observe(result, err)
	turn, err := admitObservedTurn(c.client, sessionID, reconnected, feedCtx, stopFeed, result, err, func(turn *sessionTurn) {
		turn.steerFn = func(steerCtx context.Context, operation InputOperation, input, displayInput string, contentParts []model.ContentPart) error {
			steerResult, steerErr := c.client.Steer(steerCtx, SteerRequest{
				WriteBase: WriteBase{
					OperationID: operation.id("steer"),
					SessionID:   sessionID,
				},
				Target:       turn.target,
				Input:        input,
				DisplayInput: displayInput,
				ContentParts: append([]model.ContentPart(nil), contentParts...),
			})
			operation.Observe(steerResult, steerErr)
			return CommandMutationError(steerResult, steerErr)
		}
		cancelWrite := &turnCancelWrite{
			operationID: newSessionTurnOperationID("cancel"),
			newOperationID: func() string {
				return newSessionTurnOperationID("cancel")
			},
			execute: func(cancelCtx context.Context, operationID, reason string) (CommandResult, error) {
				return c.client.Cancel(cancelCtx, CancelRequest{
					WriteBase: WriteBase{
						OperationID: operationID,
						SessionID:   sessionID,
					},
					Target: turn.target,
					Reason: reason,
				})
			},
		}
		turn.cancelFn = cancelWrite.cancel
	})
	if turn == nil {
		return nil, err
	}
	return turn, err
}

// turnCancelWrite serializes retries for one exact Turn target. An
// unclassified/unknown response keeps the operation ID so retrying can recover
// the original effect. A rejected or conflicted receipt proves that operation
// did not cancel the Turn, so the next explicit retry needs a fresh ID instead
// of replaying the durable rejection forever.
type turnCancelWrite struct {
	mu             sync.Mutex
	operationID    string
	newOperationID func() string
	execute        func(context.Context, string, string) (CommandResult, error)
}

func (w *turnCancelWrite) cancel(ctx context.Context, reason string) error {
	if w == nil || w.execute == nil || w.newOperationID == nil {
		return errors.New("controlclient: Turn cancellation is unavailable")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.operationID == "" {
		w.operationID = w.newOperationID()
	}
	result, err := w.execute(ctx, w.operationID, reason)
	commandErr := CommandMutationError(result, err)
	switch commandReceiptOutcome(result, err) {
	case OutcomeRejected, OutcomeConflicted:
		w.operationID = w.newOperationID()
	}
	return commandErr
}

func admitObservedTurn(
	client SessionClient,
	sessionID string,
	reconnected ReconnectResult,
	feedCtx context.Context,
	stopFeed context.CancelFunc,
	result CommandResult,
	err error,
	setup func(*sessionTurn),
) (*sessionTurn, error) {
	if canObserveAdmittedTurn(result, err) {
		turn := newTargetTurn(client, sessionID, reconnected, feedCtx, stopFeed, result.Target)
		if setup != nil {
			setup(turn)
		}
		go turn.relay()
		return turn, nil
	}
	if reconnected.Subscription != nil {
		_ = reconnected.Subscription.Close()
	}
	if stopFeed != nil {
		stopFeed()
	}
	if commandOutcomeUnknown(result, err) {
		return nil, unknownTurnAdmissionError(result, err)
	}
	if err != nil {
		if result.Outcome == OutcomeConflicted || result.Outcome == OutcomeRejected {
			return nil, &CommandReceiptError{Receipt: result, Err: err}
		}
		return nil, err
	}
	if result.Outcome == OutcomeConflicted || result.Outcome == OutcomeRejected {
		return nil, &CommandReceiptError{Receipt: result, Err: fmt.Errorf("controlclient: operation %q ended with outcome %q", result.OperationID, result.Outcome)}
	}
	return nil, fmt.Errorf(
		"controlclient: operation %q ended with outcome %q",
		result.OperationID,
		result.Outcome,
	)
}

func canObserveAdmittedTurn(result CommandResult, err error) bool {
	if !validSessionTurnTarget(result.Target) {
		return false
	}
	if commandOutcomeUnknown(result, err) {
		return true
	}
	return err == nil && (result.Outcome == OutcomeCommitted || result.Outcome == OutcomeAccepted)
}

// openTargetObservation establishes the feed cut before a command is
// admitted, preserving fast target output without replaying the old Session
// prefix. The caller owns stopFeed and the returned subscription on success.
func openTargetObservation(
	ctx context.Context,
	client SessionClient,
	sessionID string,
) (context.Context, context.CancelFunc, ReconnectResult, error) {
	inspected, err := client.InspectSession(ctx, StateRequest{SessionID: sessionID})
	if err != nil {
		return nil, nil, ReconnectResult{}, err
	}
	feedCtx, stopFeed := context.WithCancel(context.WithoutCancel(ctx))
	reconnected, err := client.Reconnect(feedCtx, ReconnectRequest{
		SessionID: sessionID,
		Cursor:    strings.TrimSpace(inspected.BoundaryCursor),
	})
	if err != nil {
		stopFeed()
		return nil, nil, ReconnectResult{}, err
	}
	if reconnected.Subscription == nil {
		stopFeed()
		return nil, nil, ReconnectResult{}, errors.New("controlclient: Session reconnect returned no subscription")
	}
	return feedCtx, stopFeed, reconnected, nil
}

func newTargetTurn(
	client SessionClient,
	sessionID string,
	reconnected ReconnectResult,
	feedCtx context.Context,
	stopFeed context.CancelFunc,
	target TurnTarget,
) *sessionTurn {
	return &sessionTurn{
		client:       client,
		sessionID:    strings.TrimSpace(sessionID),
		target:       target,
		feedCtx:      feedCtx,
		stopFeed:     stopFeed,
		subscription: reconnected.Subscription,
		events:       make(chan eventstream.Envelope),
		done:         make(chan struct{}),
	}
}

type sessionTurn struct {
	client    SessionClient
	sessionID string
	target    TurnTarget
	feedCtx   context.Context
	stopFeed  context.CancelFunc
	steerFn   func(context.Context, InputOperation, string, string, []model.ContentPart) error
	cancelFn  func(context.Context, string) error

	mu           sync.RWMutex
	subscription FeedSubscription
	err          error

	events    chan eventstream.Envelope
	done      chan struct{}
	closeOnce sync.Once
}

func (t *sessionTurn) SessionID() string {
	if t == nil {
		return ""
	}
	return t.sessionID
}

func (t *sessionTurn) Target() TurnTarget {
	if t == nil {
		return TurnTarget{}
	}
	return t.target
}

func (t *sessionTurn) Events() <-chan eventstream.Envelope {
	if t == nil {
		closed := make(chan eventstream.Envelope)
		close(closed)
		return closed
	}
	return t.events
}

func (t *sessionTurn) ResolveApproval(
	ctx context.Context,
	resolution ApprovalResolution,
) error {
	if t == nil || t.client == nil {
		return errors.New("controlclient: Session turn is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestID := strings.TrimSpace(string(resolution.RequestID))
	if requestID == "" {
		return errors.New("controlclient: approval request ID is required")
	}
	// Target identifies the admitted execution, including restoration of its
	// external controller. The pre-admission controller epoch can change during
	// that restoration; it cannot fence writes to an already accepted Turn.
	_, err := t.client.ResolveApproval(ctx, ResolveApprovalRequest{
		WriteBase: WriteBase{
			OperationID: newSessionTurnOperationID("approval"),
			SessionID:   t.sessionID,
		},
		Target:            t.target,
		ApprovalRequestID: requestID,
		Outcome:           strings.TrimSpace(resolution.Outcome),
		OptionID:          strings.TrimSpace(resolution.OptionID),
		Approved:          resolution.Approved,
		Reason:            strings.TrimSpace(resolution.Reason),
		ReviewText:        strings.TrimSpace(resolution.ReviewText),
	})
	return err
}

// Steer submits additional prompt content to this exact active Turn.
// The target and controller epoch captured at admission fence the write
// without asking a Surface to reconstruct live identity.
func (t *sessionTurn) Steer(ctx context.Context, input, displayInput string, contentParts []model.ContentPart) error {
	return t.SteerWithOperation(ctx, InputOperation{}, input, displayInput, contentParts)
}

// SteerWithOperation binds an issued input identity to this exact live target.
func (t *sessionTurn) SteerWithOperation(
	ctx context.Context,
	operation InputOperation,
	input string,
	displayInput string,
	contentParts []model.ContentPart,
) error {
	if t == nil || t.client == nil {
		return errors.New("controlclient: Session turn is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	input = strings.TrimSpace(input)
	displayInput = strings.TrimSpace(displayInput)
	if input == "" && len(contentParts) == 0 {
		return errors.New("controlclient: Session steer requires prompt input")
	}
	if displayInput == input {
		displayInput = ""
	}
	if operation.ExpectedTarget != (TurnTarget{}) && operation.ExpectedTarget != t.target {
		return NewOutcomeError(OutcomeRejected, errors.New("the selected Turn changed before steering"))
	}
	if t.steerFn == nil {
		return errors.New("controlclient: target Turn does not accept conversation steer input")
	}
	return t.steerFn(ctx, operation, input, displayInput, contentParts)
}

func (t *sessionTurn) Cancel(ctx context.Context, reason string) error {
	if t == nil || t.client == nil {
		return errors.New("controlclient: Session turn is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if t.cancelFn == nil {
		return errors.New("controlclient: target Turn cannot be cancelled")
	}
	return t.cancelFn(ctx, strings.TrimSpace(reason))
}

func (t *sessionTurn) Err() error {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.err
}

func (t *sessionTurn) Close() error {
	if t == nil {
		return nil
	}
	var closeErr error
	t.closeOnce.Do(func() {
		t.stopFeed()
		t.mu.RLock()
		subscription := t.subscription
		t.mu.RUnlock()
		if subscription != nil {
			closeErr = subscription.Close()
		}
		<-t.done
	})
	return closeErr
}

func (t *sessionTurn) relay() {
	defer close(t.events)
	defer close(t.done)
	defer t.stopFeed()
	defer func() {
		t.mu.RLock()
		subscription := t.subscription
		t.mu.RUnlock()
		if subscription != nil {
			_ = subscription.Close()
		}
	}()

	t.mu.RLock()
	subscription := t.subscription
	t.mu.RUnlock()
	if subscription == nil {
		t.setErr(errors.New("controlclient: Session turn lost its feed subscription"))
		return
	}
	assembler := &FeedDeliveryAssembler{}
	forwardedTarget := false
	for {
		select {
		case delivery, open := <-subscription.Deliveries():
			if !open {
				if assembler.Pending() {
					t.setErr(errors.New("controlclient: Session replacement ended before commit"))
					return
				}
				if err := subscription.Err(); err != nil {
					t.setErr(err)
					return
				}
				t.setErr(errors.New("controlclient: Session feed closed before the target terminal"))
				return
			}
			events, replacement, err := assembler.Accept(delivery)
			if err != nil {
				t.setErr(err)
				return
			}
			if replacement && forwardedTarget {
				t.setErr(errorcode.New(errorcode.Conflict, "controlclient: Session replacement crossed an active Turn output boundary"))
				return
			}
			for _, envelope := range events {
				if !sessionTurnEnvelopeMatches(t.sessionID, t.target, envelope) {
					continue
				}
				terminal, delivered := t.forwardTargetEnvelope(envelope)
				forwardedTarget = forwardedTarget || !eventstream.IsSessionNotice(envelope)
				if terminal || !delivered {
					return
				}
			}
		case <-t.feedCtx.Done():
			return
		}
	}
}

// forwardTargetEnvelope returns terminal=true after delivering the target
// terminal. delivered=false means observation was explicitly detached.
func (t *sessionTurn) forwardTargetEnvelope(envelope eventstream.Envelope) (terminal bool, delivered bool) {
	if !sessionTurnEnvelopeMatches(t.sessionID, t.target, envelope) {
		return false, true
	}
	select {
	case <-t.feedCtx.Done():
		return false, false
	case t.events <- eventstream.CloneEnvelope(envelope):
	}
	return eventstream.IsTurnTerminalLifecycle(envelope), true
}

func (t *sessionTurn) setErr(err error) {
	if err == nil {
		return
	}
	t.mu.Lock()
	if t.err == nil {
		t.err = err
	}
	t.mu.Unlock()
}

func sessionTurnEnvelopeMatches(
	sessionID string,
	target TurnTarget,
	envelope eventstream.Envelope,
) bool {
	if actual := strings.TrimSpace(envelope.SessionID); actual != "" && actual != sessionID {
		return false
	}
	if envelope.SessionID == sessionID && eventstream.IsSessionNotice(envelope) {
		return true
	}
	handleID := strings.TrimSpace(envelope.HandleID)
	runID := strings.TrimSpace(envelope.RunID)
	turnID := strings.TrimSpace(envelope.TurnID)
	if handleID == strings.TrimSpace(target.HandleID) &&
		runID == strings.TrimSpace(target.RunID) &&
		turnID == strings.TrimSpace(target.TurnID) {
		return true
	}
	// Canonical Session replay retains the durable Turn ID but intentionally
	// lacks live transport Handle/Run IDs. The command receipt is Control's
	// trusted target, so accept only a durable identity-free projection for that
	// exact Turn. Partial or conflicting transport identity still fails closed.
	return handleID == "" && runID == "" && turnID != "" &&
		turnID == strings.TrimSpace(target.TurnID) && isDurableFeedEnvelope(envelope)
}

func validSessionTurnTarget(target TurnTarget) bool {
	return strings.TrimSpace(target.HandleID) != "" &&
		strings.TrimSpace(target.RunID) != "" &&
		strings.TrimSpace(target.TurnID) != ""
}

func newSessionTurnOperationID(kind string) string {
	return "session-turn-" + strings.TrimSpace(kind) + "-" + uuid.NewString()
}

var _ SessionTurnStarter = (*SessionTurnClient)(nil)
var _ SessionTurn = (*sessionTurn)(nil)
var _ TargetTurn = (*sessionTurn)(nil)
