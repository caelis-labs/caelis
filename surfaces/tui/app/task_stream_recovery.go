package tuiapp

import (
	"time"

	tea "charm.land/bubbletea/v2"
)

const taskStreamRecoveryBudget = 35 * time.Second
const taskStreamRecoveryCooldown = 30 * time.Second

// An idle participant can start another activity. Only a permanent rejection
// requires an explicit reopen before attempting observation again.
type childStreamStop uint8

const (
	childStreamOpen childStreamStop = iota
	childStreamFinished
	childStreamExhausted
	childStreamRejected
)

func (v *subagentOutputView) outputUnavailable() bool {
	return v.streamStop == childStreamExhausted || v.streamStop == childStreamRejected
}

func (m *Model) stopChildObservation(callID string, reason childStreamStop) {
	view := m.subagentOutputViews[callID]
	view.history = nil
	view.streamRecovering = false
	view.streamStop = reason
	view.touch(true)
	delete(m.taskStreamResolveTokens, callID)
	delete(m.taskStreamResolveRetries, callID)
	delete(m.taskStreamRecovery, callID)
	if taskID := m.taskStreamIDsByCallID[callID]; taskID != "" {
		delete(m.taskStreamWanted, taskID)
		delete(m.taskStreamTokens, taskID)
		delete(m.taskStreamRetries, taskID)
	}
}

// Idle history gets a short retry window for a racing directory or spool
// publication. Only active participants need recurring recovery windows.
func (m *Model) retryChildObservation(callID string, attempt int, err error, retry func(bool) tea.Msg) tea.Cmd {
	idle := m.subagentOutputCurrentStatus(m.subagentOutputViews[callID]) != subagentOutputRunning
	delay := taskStreamRetryBackoff(attempt)
	cooldown := !m.taskStreamRetryWithinBudget(callID, time.Now()) || (idle || err == nil) && attempt > taskStreamCleanExitRetries
	if cooldown {
		if idle {
			m.stopChildObservation(callID, childStreamExhausted)
			return nil
		}
		delay = taskStreamRecoveryCooldown
	}
	m.setTaskStreamRecovering(callID, true)
	return tea.Tick(delay, func(time.Time) tea.Msg { return retry(cooldown) })
}

func (m *Model) setTaskStreamRecovering(callID string, recovering bool) {
	if view := m.subagentOutputViews[callID]; view != nil && view.streamRecovering != recovering {
		view.streamRecovering = recovering
		view.touch(true)
	}
}

// Resolution, subscription and replacement failures share one recovery
// episode. A snapshot alone is not proof of a stable live follower.
func (m *Model) taskStreamRetryWithinBudget(callID string, now time.Time) bool {
	deadline := m.taskStreamRecoveryDeadline(callID, now)
	return now.Add(taskStreamRetryBackoff(taskStreamRetryBackoffCap)).Before(deadline)
}

func (m *Model) taskStreamRecoveryDeadline(callID string, now time.Time) time.Time {
	if m.taskStreamRecovery == nil {
		m.taskStreamRecovery = make(map[string]time.Time)
	}
	deadline := m.taskStreamRecovery[callID]
	if deadline.IsZero() {
		deadline = now.Add(taskStreamRecoveryBudget)
		m.taskStreamRecovery[callID] = deadline
	}
	return deadline
}

func (m *Model) noteTaskStreamFollowing(taskID string, now time.Time) {
	if m.taskStreamFollowing == nil {
		m.taskStreamFollowing = make(map[string]time.Time)
	}
	if m.taskStreamFollowing[taskID].IsZero() {
		m.taskStreamFollowing[taskID] = now
	}
	if now.Sub(m.taskStreamFollowing[taskID]) >= 5*time.Second {
		delete(m.taskStreamRecovery, m.taskStreamCallIDsByID[taskID])
		delete(m.taskStreamRetries, taskID)
	}
}
