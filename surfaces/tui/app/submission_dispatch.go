package tuiapp

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
)

const (
	defaultRendererFPS     = 60
	maximumRendererFPS     = 120
	submissionRenderFrames = 2
)

type submissionDispatchMsg struct {
	imageErr       error
	submission     Submission
	turnGeneration uint64
}

// The Control bridge reports this when navigation wins the dispatch lock.
// It carries the original identity even if its Session is already unmounted.
type submissionUndispatchedMsg struct {
	localID     uint64
	operationID string
}

// A late fence reply restores the unsent intent. Deferred input drains on
// successful Turn completion or an explicit reattachment, where the model
// knows the current Session and can use ordinary idle admission.
func (m *Model) deferUndispatchedPrompt(msg submissionUndispatchedMsg) {
	if msg.localID == 0 || msg.operationID == "" {
		return
	}
	deferPrompt := func(queue pendingPromptQueue) bool {
		for i := range queue {
			p := &queue[i]
			if p.localID == msg.localID && p.operationID == msg.operationID &&
				(p.state == pendingPromptDispatched || p.state == pendingPromptUnknown) {
				p.deferUntilIdle()
				return true
			}
		}
		return false
	}
	if deferPrompt(m.pendingQueue) {
		m.markViewportStructureDirty()
		m.syncViewportContent()
		return
	}
	for _, draft := range m.sessionDrafts {
		if deferPrompt(draft.pending) {
			return
		}
	}
}

type scheduledSubmissionDispatch struct {
	turnGeneration uint64
	mode           SubmissionMode
}

func (m *Model) scheduleSubmissionDispatch(submission Submission) tea.Cmd {
	if m == nil {
		return nil
	}
	turnGeneration := m.liveTurn.generation
	submission.viewGeneration = m.viewGeneration
	m.registerSubmissionDispatch(submission, turnGeneration)
	delay := submissionRenderDelay(m.cfg.RenderFPS)
	return tea.Tick(delay, func(time.Time) tea.Msg {
		ready := cloneSubmission(submission)
		err := bindImages(ready.Attachments)
		return submissionDispatchMsg{
			imageErr:       err,
			submission:     ready,
			turnGeneration: turnGeneration,
		}
	})
}

func (m *Model) registerSubmissionDispatch(submission Submission, turnGeneration uint64) {
	if m == nil || submission.localID == 0 {
		return
	}
	if m.submissionDispatches == nil {
		m.submissionDispatches = make(map[uint64]scheduledSubmissionDispatch)
	}
	m.submissionDispatches[submission.localID] = scheduledSubmissionDispatch{
		turnGeneration: turnGeneration,
		mode:           submission.Mode,
	}
}

func (m *Model) takeSubmissionDispatch(msg submissionDispatchMsg) bool {
	if m == nil || msg.submission.localID == 0 {
		return false
	}
	scheduled, ok := m.submissionDispatches[msg.submission.localID]
	if !ok || scheduled.turnGeneration != msg.turnGeneration || scheduled.mode != msg.submission.Mode {
		return false
	}
	delete(m.submissionDispatches, msg.submission.localID)
	return true
}

func (m *Model) revokeSubmissionDispatchesForTurn(turnGeneration uint64) {
	if m == nil || turnGeneration == 0 {
		return
	}
	for localID, scheduled := range m.submissionDispatches {
		if scheduled.turnGeneration != turnGeneration {
			continue
		}
		delete(m.submissionDispatches, localID)
		pending, _ := m.pendingQueue.removeLocalID(localID)
		for _, item := range pending.attachments {
			if job := item.preparation; job != nil {
				select {
				case <-job.done: // Preserve ready files for history.
				default:
					job.cancel()
				}
			}
		}
		m.markViewportStructureDirty()
	}
}

func (m *Model) revokeProvisionalTurnDispatch() bool {
	if m == nil || !m.turnRunning() {
		return false
	}
	turnGeneration := m.liveTurn.generation
	for _, scheduled := range m.submissionDispatches {
		if scheduled.turnGeneration == turnGeneration && scheduled.mode == SubmissionModeDefault {
			m.revokeSubmissionDispatchesForTurn(turnGeneration)
			return true
		}
	}
	return false
}

func (m *Model) revokeOverlaySubmissionDispatches() {
	if m == nil {
		return
	}
	for localID, scheduled := range m.submissionDispatches {
		if scheduled.mode == SubmissionModeOverlay {
			delete(m.submissionDispatches, localID)
		}
	}
}

func submissionRenderDelay(renderFPS int) time.Duration {
	if renderFPS <= 0 {
		renderFPS = defaultRendererFPS
	}
	if renderFPS > maximumRendererFPS {
		renderFPS = maximumRendererFPS
	}
	return time.Duration(submissionRenderFrames) * time.Second / time.Duration(renderFPS)
}

func (m *Model) handleSubmissionDispatch(msg submissionDispatchMsg) (tea.Model, tea.Cmd) {
	if m == nil || !m.takeSubmissionDispatch(msg) || m.cfg.ExecuteLine == nil {
		return m, nil
	}
	submission := cloneSubmission(msg.submission)
	if submission.OperationID != "" && m.pendingQueue.scheduled(submission.localID) == nil {
		return m, nil
	}
	if m.sessionObservationRecovering || m.sessionHistoryFailed || submission.viewGeneration != m.viewGeneration {
		// This render-yield request has not been sent. Keep it explicitly queued;
		// recovery must never retarget it to a new Host or active Turn.
		if _, ok := m.pendingQueue.deferScheduled(submission.localID); ok {
			m.markViewportStructureDirty()
			m.syncViewportContent()
		}
		return m, nil
	}
	if msg.imageErr != nil {
		// Nothing reached Control. Reject only this preview and let any
		// independent follow-up take the normal idle queue path.
		m.handleFailedSubmission(submission, appserver.OutcomeRejected)
		m.commitLine(terminalErrorLine(msg.imageErr))
		if submission.Mode == SubmissionModeDefault && msg.turnGeneration == m.liveTurn.generation && !m.liveTurn.observed {
			return m, m.finishLiveTurn(time.Now(), false, nil)
		}
		m.syncViewportContent()
		return m, nil
	}
	if submission.Mode != SubmissionModeActiveTurn {
		if submission.OperationID != "" && !m.pendingQueue.markDispatched(submission.localID) {
			return m, nil
		}
		return m, m.executeLineCmd(submission)
	}
	if m.turnRunning() && m.liveTurn.generation == msg.turnGeneration {
		if !m.pendingQueue.markDispatched(submission.localID) {
			return m, nil
		}
		return m, m.executeLineCmd(submission)
	}

	// A successful terminal may overtake the render yield. Recover only the
	// exact still-undispatched prompt and submit it as ordinary idle work. An
	// abort returns the entry to the queue, making this message a no-op. If another
	// Turn has started meanwhile, forceIdle queues the prompt behind that Turn
	// rather than steering a different exact target.
	pending, ok := m.pendingQueue.deferScheduled(submission.localID)
	if !ok {
		return m, nil
	}
	return m.submitPendingPromptAsIdle(pending)
}

func cloneSubmission(submission Submission) Submission {
	submission.Attachments = cloneAttachments(submission.Attachments)
	return submission
}
