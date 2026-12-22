package tuiapp

import (
	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"maps"
)

const sessionHistoryLoadingHint = "Loading session history…"

// A history build owns a private document, with no subscriptions or rendering.
// The Update loop feeds it bounded batches while the previous view stays usable.
type sessionHistoryPositionMsg struct{ before string }
type sessionHistoryResetMsg struct{}
type sessionHistoryReplacementMsg struct{ state appserver.SessionState }

type sessionHistoryBuild struct {
	start             sessionViewStartMsg
	model             *Model
	pendingNavigation bool
	before            string
	mcpNotices        []eventstream.Envelope
}

func (m *Model) beginSessionHistory(start sessionViewStartMsg) tea.Cmd {
	m.cancelEarlierHistory("")
	if m.cfg.ControlService != nil && start.state.SessionID != m.currentSessionID {
		m.cfg.controllerConfig, m.cfg.controllerEpoch = nil, ""
		m.cfg.CommandDetails = nil
		m.setCommands(controlprompt.WithoutNames(DefaultCommands(), "compact"))
	}
	cfg := m.cfg
	cfg.ProgramSender, cfg.TaskStreams, cfg.ControlService = nil, nil, nil
	cfg.NoAnimation, cfg.ShowWelcomeCard = true, false
	builder := newModelWithTheme(cfg, m.theme)
	builder.historyBuilding = true
	builder.beginDeferredViewportSync()
	builder.applySessionReconnectState(start.state)
	if start.state.SessionID == m.currentSessionID {
		builder.subagentRosterTasks = maps.Clone(m.subagentRosterTasks)
	}
	pending := m.sessionSwitchPending
	if m.sessionHistory != nil {
		pending = m.sessionHistory.pendingNavigation
	}
	m.sessionHistory = &sessionHistoryBuild{start: start, model: builder, pendingNavigation: pending}
	if !start.recovery {
		m.sessionSwitchPending = true
	}
	return m.showSessionHistoryLoading()
}

func (m *Model) showSessionHistoryLoading() tea.Cmd {
	if m.dismissWelcomeCard() {
		m.syncViewportContent()
	}
	m.removeHintsByText(sessionHistoryLoadingHint)
	return tea.Batch(
		m.showHint(sessionHistoryLoadingHint, hintOptions{priority: HintPriorityHigh}),
		m.scheduleSpinnerTick(),
	)
}

func (m *Model) abortSessionHistory() {
	m.removeHintsByText(sessionHistoryLoadingHint)
	if m.sessionHistory != nil {
		m.sessionHistoryFailed = true
	}
	m.sessionHistory = nil
	m.sessionSwitchPending = false
}

func (m *Model) commitSessionHistory() tea.Cmd {
	build := m.sessionHistory
	if build == nil {
		return nil
	}
	m.removeHintsByText(sessionHistoryLoadingHint)
	m.sessionHistory = nil
	m.sessionHistoryFailed = false
	m.sessionObservationRecovering = false
	m.removeHintsByText(sessionObservationRecoveryHint)
	m.sessionSwitchPending = (build.start.automatic || build.start.recovery) && build.pendingNavigation
	// Input entered before the first attachment has no Session owner yet.
	// Adopt it at the atomic commit, including explicit startup /resume, but
	// never overwrite a draft already retained for the selected Session.
	_, retainedDraft := m.sessionDrafts[build.start.state.SessionID]
	claimDraft := m.currentSessionID == "" && build.start.state.SessionID != "" &&
		!build.start.replacement && !build.start.recovery && !retainedDraft
	sameSession := m.currentSessionID == build.start.state.SessionID
	var localInputs []*UserNarrativeBlock
	if sameSession || claimDraft {
		localInputs = m.localInputsMissingFromHistory(build.model.doc)
	}
	if claimDraft {
		m.saveSessionDraft()
		if draft, ok := m.sessionDrafts[""]; ok {
			m.sessionDrafts[build.start.state.SessionID] = draft
		}
	}
	m.beginDeferredViewportSync()
	defer m.endDeferredViewportSync()
	var cmd tea.Cmd
	previousChildren := m.subagentOutputViews
	if build.start.recovery && sameSession {
		cmd = m.restoreSessionObservationState(build.start.state)
	} else if !build.start.replacement {
		cmd = m.applySessionReconnectState(build.start.state)
		if build.start.recovery && build.start.state.Approval.Active != nil {
			m.sessionApprovalRefreshPending = string(build.start.state.Approval.Active.RequestID)
		}
	}
	if claimDraft {
		delete(m.sessionDrafts, "")
	}
	if build.start.state.SessionID == "" {
		return cmd
	}
	b := build.model
	confirmed := uint64(0)
	if sameSession && m.sessionRead.sessionID == b.sessionRead.sessionID {
		confirmed = m.sessionRead.confirmed
	}
	m.sessionRead = b.sessionRead
	m.sessionRead.confirmed = confirmed
	m.sessionHistoryBefore = build.before
	if !sameSession && !claimDraft {
		// Navigation mounted the destination's own unresolved sends.
		m.reconcileUserInputs(b.doc)
	}
	m.doc = b.doc
	m.seenCompactCheckpoints = b.seenCompactCheckpoints
	m.compactNoticePair = compactNoticePairState{}
	m.mainTimelineTailID = b.mainTimelineTailID
	m.mainAnchorBlockIDs = b.mainAnchorBlockIDs
	m.participantTurnIDs = b.participantTurnIDs
	m.activeParticipantTurnSessionID = b.activeParticipantTurnSessionID
	m.subagentOutputViews = b.subagentOutputViews
	if sameSession && (build.start.replacement || build.start.recovery) {
		// Directory-discovered children need not have a StartThread display
		// event in the parent history (for example, an external ACP controller).
		for callID, previous := range previousChildren {
			if m.subagentOutputViews[callID] == nil {
				m.subagentOutputViews[callID] = previous
			}
		}
		for callID, view := range m.subagentOutputViews {
			if previous := previousChildren[callID]; previous != nil && previous.taskHandle == view.taskHandle {
				m.subagentOutputViews[callID] = previous
			}
		}
	}
	m.planEntries = b.planEntries
	m.streamLine = b.streamLine
	m.pendingLogBuffer = b.pendingLogBuffer
	m.logStreamBuffer = b.logStreamBuffer
	m.transientBlockID = b.transientBlockID
	m.transientIsRetry = b.transientIsRetry
	m.transientRemove = b.transientRemove
	if !build.start.replacement {
		m.statusUsageTotal = b.statusUsageTotal
		m.statusEstimatedTotal = b.statusEstimatedTotal
		m.statusUsageWindow = b.statusUsageWindow
		m.statusUsageControllerEpoch = b.statusUsageControllerEpoch
		m.statusUsageIdentityKnown = b.statusUsageIdentityKnown
		m.statusContext = b.statusContext
		m.statusView.Tokens = b.statusView.Tokens
	}
	m.refreshHistoryTailState()
	m.restoreLocalInputs(localInputs)
	m.seedReconnectReplayExploration()
	m.markViewportStructureDirty()
	m.syncViewportContent()
	m.reconcileSubagentDirectoryViews()
	m.reconcileSubagentOutputTaskStreams()
	commands := []tea.Cmd{cmd, m.ensureSubagentDirectoryWatch(), m.refreshAgentSlashCommandsCmd()}
	for _, p := range m.pendingQueue {
		if p.state == pendingPromptUnknown || p.state == pendingPromptDispatched {
			commands = append(commands, m.lookupInputReceipt(p.operationID))
		}
	}
	for _, notice := range build.mcpNotices {
		commands = append(commands, m.showMCPStartupHint(notice))
	}
	return tea.Batch(commands...)
}
