package tuiapp

import (
	"errors"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/display"
	"github.com/caelis-labs/caelis/internal/acpbridge"
)

func (m *Model) turnRunning() bool {
	return m != nil && m.liveTurn.Active
}

func (m *Model) beginLiveTurn(mode SubmissionMode, divider bool, startedAt time.Time) {
	if m == nil {
		return
	}
	m.runningHintTracker.endTurn()
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	m.nextLiveTurnGeneration++
	if m.nextLiveTurnGeneration == 0 {
		m.nextLiveTurnGeneration++
	}
	m.liveTurn.Active = true
	m.liveTurn.observed = false
	m.liveTurn.Mode = mode
	m.liveTurn.Divider = divider
	m.liveTurn.StartedAt = startedAt
	m.liveTurn.generation = m.nextLiveTurnGeneration
	m.liveTurn.LastDuration = 0
	m.liveTurn.HasLastDuration = false
	m.compactNoticePair = compactNoticePairState{}
	m.startRunningAnimation()
}

func (m *Model) stopLiveTurn() {
	if m == nil {
		return
	}
	m.liveTurn.Active = false
	m.stopRunningAnimation()
}

func (m *Model) finishLiveTurnFromEnvelope(env eventstream.Envelope) (tea.Cmd, bool) {
	if m == nil || !isMainTurnTerminalLifecycle(env) {
		return nil, false
	}
	err := errorFromTerminalLifecycle(env)
	interrupted := err == nil && liveTurnLifecycleInterrupted(env)
	cmd := m.finishLiveTurn(liveTurnEndedAt(env), interrupted, err)
	return cmd, true
}

func isMainTurnTerminalLifecycle(env eventstream.Envelope) bool {
	return eventstream.IsTurnTerminalLifecycle(env)
}

func terminalLifecycleForTaskResult(msg TaskResultMsg, occurredAt time.Time) eventstream.Envelope {
	switch {
	case msg.Interrupted:
		reason := "interrupted"
		if msg.Err != nil {
			reason = display.UserVisibleError(msg.Err)
		}
		return eventstream.TurnCancelled("", "", "", reason, occurredAt)
	case msg.Err != nil:
		return eventstream.TurnFailed("", "", "", display.UserVisibleError(msg.Err), occurredAt)
	default:
		return eventstream.TurnCompleted("", "", "", occurredAt)
	}
}

func (m *Model) finishLiveTurn(endedAt time.Time, interrupted bool, err error) tea.Cmd {
	if m == nil {
		return nil
	}
	if !m.turnRunning() {
		return nil
	}
	if interrupted {
		m.discardActiveLogStream()
	} else {
		m.flushStream()
	}
	m.finalizeMainTimelineTail(interrupted, err)
	participantFailureAlreadyRendered := m.activeParticipantTurnHasFailureNotice(err)
	participantFooterAlreadyRendered := m.finalizeActiveParticipantTurn(interrupted, err)
	m.captureLiveTurnDuration(endedAt)
	aborted := err != nil || interrupted
	nextPending, hasNextPending := m.pendingQueue.onTurnEnd(aborted)
	m.runningInterruptRequested = false
	m.sandboxProgress = nil
	m.stopLiveTurn()
	m.compactNoticePair = compactNoticePairState{}
	m.planEntries = m.planEntries[:0]
	// The composer remains usable while a turn runs. Preserve any image draft
	// added after the current submission; the submission path already clears
	// attachments that were actually sent.
	m.syncTextareaChrome()
	if m.wizardOverlay == nil {
		m.clearInputOverlays()
	}
	if err != nil && !interrupted {
		errText := strings.TrimSpace(err.Error())
		isPromptCancel := errText == "cli: input interrupted" ||
			errText == "cli: input eof" ||
			errText == PromptErrInterrupt ||
			errText == PromptErrEOF
		if !isPromptCancel && !participantFailureAlreadyRendered {
			m.commitLine(terminalErrorLine(err))
		}
	}
	if m.liveTurn.Divider && !participantFooterAlreadyRendered {
		m.appendTurnDividerIfNeeded(m.userTurnDividerLabel())
	}
	m.liveTurn.Divider = false
	m.ensureViewportLayout()
	m.syncViewportContent()
	resumeAnimationCmd := m.resumeRunningAnimationIfNeeded()
	if hasNextPending {
		_, cmd := m.submitPendingPrompt(nextPending)
		return tea.Batch(tea.ClearScreen, cmd, resumeAnimationCmd)
	}
	return tea.Batch(tea.ClearScreen, resumeAnimationCmd)
}

func (m *Model) activeParticipantTurnHasFailureNotice(err error) bool {
	if m == nil || err == nil {
		return false
	}
	failureText := singleLineErrorText(display.UserVisibleError(err))
	if failureText == "" {
		return false
	}
	block := m.findParticipantTurnBlock(m.activeParticipantTurnSessionID)
	if block == nil {
		return false
	}
	for i := len(block.Events) - 1; i >= 0; i-- {
		event := block.Events[i]
		if event.Kind == SENotice && singleLineErrorText(event.Text) == failureText {
			return true
		}
	}
	return false
}

func (m *Model) captureLiveTurnDuration(endedAt time.Time) {
	if m == nil || m.liveTurn.StartedAt.IsZero() {
		return
	}
	if endedAt.IsZero() || endedAt.Before(m.liveTurn.StartedAt) {
		endedAt = time.Now()
	}
	m.liveTurn.LastDuration = endedAt.Sub(m.liveTurn.StartedAt)
	m.liveTurn.HasLastDuration = true
	m.liveTurn.StartedAt = time.Time{}
}

func (m *Model) captureLiveTurnDurationFromMainBlock(block *MainACPTurnBlock) {
	if m == nil || block == nil || m.liveTurn.HasLastDuration {
		return
	}
	if block.StartedAt.IsZero() || block.EndedAt.IsZero() || !block.EndedAt.After(block.StartedAt) {
		return
	}
	m.liveTurn.LastDuration = block.EndedAt.Sub(block.StartedAt)
	m.liveTurn.HasLastDuration = true
}

func liveTurnEndedAt(env eventstream.Envelope) time.Time {
	if !env.OccurredAt.IsZero() {
		return env.OccurredAt
	}
	return time.Now()
}

func errorFromTerminalLifecycle(env eventstream.Envelope) error {
	if env.Err != nil {
		return env.Err
	}
	if env.Kind == eventstream.KindError && strings.TrimSpace(env.Error) != "" {
		return errors.New(env.Error)
	}
	if env.Lifecycle == nil {
		return nil
	}
	// Only a local cancellation should discard a partial external reply.
	if stop := acpbridge.PromptStopFromTerminal(env); stop != nil && stop.State != eventstream.LifecycleStateCancelled {
		return stop
	}
	state := strings.ToLower(strings.TrimSpace(env.Lifecycle.State))
	switch state {
	case eventstream.LifecycleStateFailed:
		if reason := strings.TrimSpace(env.Lifecycle.Reason); reason != "" {
			return errors.New(reason)
		}
		return errors.New("turn failed")
	default:
		return nil
	}
}

func liveTurnLifecycleInterrupted(env eventstream.Envelope) bool {
	if env.Lifecycle == nil {
		return false
	}
	state := strings.ToLower(strings.TrimSpace(env.Lifecycle.State))
	return state == eventstream.LifecycleStateInterrupted ||
		state == eventstream.LifecycleStateCancelled ||
		state == "canceled"
}
