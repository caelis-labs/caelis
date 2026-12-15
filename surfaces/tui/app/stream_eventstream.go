package tuiapp

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/display"
	"github.com/caelis-labs/caelis/surfaces/internal/transcript"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

func (m *Model) handleACPEventEnvelope(env eventstream.Envelope) (tea.Model, tea.Cmd) {
	if m.currentSessionID != "" && env.SessionID != "" && env.SessionID != m.currentSessionID {
		return m, nil
	}
	if isMCPStartupNotice(env) {
		return m, m.showMCPStartupHint(env)
	}
	if !m.historyBuilding && (env.Scope == "" || env.Scope == eventstream.ScopeMain) {
		switch eventstream.UpdateType(env.Update) {
		case eventstream.UpdateAvailableCmds:
			return m, m.refreshAgentSlashCommandsCmd()
		case eventstream.UpdateConfigOption, eventstream.UpdateCurrentMode:
			return m, tea.Batch(m.statusRefreshCmd(), m.refreshAgentSlashCommandsCmd())
		}
	}
	m.observeTaskStreamSession(env)
	currentActivity := m.observeLiveActivityTurn(env)
	if approvalSettled(env) {
		m.dismissApproval(string(env.ApprovalRequestID))
	}
	if env.Kind == eventstream.KindLifecycle && env.Lifecycle != nil && env.Lifecycle.State == eventstream.LifecycleStateRunning && (env.Scope == "" || env.Scope == eventstream.ScopeMain) && env.ApprovalRequestID == "" {
		if !m.turnRunning() && currentActivity {
			m.beginLiveTurn(SubmissionModeDefault, true, env.OccurredAt)
		}
		m.liveTurn.observed = m.viewGeneration != 0
	}
	if env.Err != nil || env.Kind == eventstream.KindError {
		if text := display.UserVisibleError(env.Err); text != "" {
			env.Error = text
		}
	}
	if isMainTurnTerminalLifecycle(env) {
		if m.turnRunning() && !currentActivity {
			return m, nil
		}
		if !m.turnRunning() && !terminalLifecycleHasTranscriptIdentity(env) {
			return m, nil
		}
		presentation := m.projectACPEnvelopePresentation(env)
		model, cmd := m.handleTranscriptEventsMsg(presentation)
		if next, ok := model.(*Model); ok {
			m = next
		}
		var finishCmd tea.Cmd
		if currentActivity {
			finishCmd, _ = m.finishLiveTurnFromEnvelope(env)
		}
		return m, tea.Batch(cmd, finishCmd)
	}
	presentation := m.projectACPEnvelopePresentation(env)
	if m.suppressPairedCompactNotice(env) {
		// Command feedback can win the notice race without carrying a budget.
		for _, event := range presentation.Events {
			m.applyCheckpointBudget(event)
		}
		return m, nil
	}
	model, cmd := m.handleTranscriptEventsMsg(presentation)
	if next, ok := model.(*Model); ok {
		m = next
	}
	m.observeTaskPanelStreamOwner(env)
	if !currentActivity {
		return m, cmd
	}
	return m, tea.Batch(m.applyACPRunningActivity(env, presentation.Events), cmd)
}

// projectACPEnvelopePresentation normalizes each Envelope once. Transcript
// mutation and live activity remain separate Surface consumers of the same
// typed projection; neither re-parses Task/Spawn relations independently.
func (m *Model) projectACPEnvelopePresentation(env eventstream.Envelope) TranscriptEventsMsg {
	return transcriptEventsMsg(m.projectACPEventToTranscriptEvents(env))
}

func transcriptEventsMsg(events []TranscriptEvent) TranscriptEventsMsg {
	return TranscriptEventsMsg{Events: events}
}

type compactNoticeSource uint8

const (
	compactNoticeSourceCanonical compactNoticeSource = iota + 1
	compactNoticeSourceTransient
)

// suppressPairedCompactNotice folds the two live projections of one checkpoint.
// Legacy notices without a checkpoint ID pair in Turn order.
func (m *Model) suppressPairedCompactNotice(env eventstream.Envelope) bool {
	if m == nil || (env.Scope != "" && env.Scope != eventstream.ScopeMain) {
		return false
	}
	source := compactNoticeSource(0)
	switch {
	case env.Kind == eventstream.KindSessionUpdate && eventstream.UpdateType(env.Update) == eventstream.UpdateCompact:
		if m.duplicateCompactCheckpoint(env.EventID) {
			return true
		}
		source = compactNoticeSourceCanonical
	case env.Kind == eventstream.KindNotice && (env.NoticeKind == eventstream.NoticeKindCompact ||
		strings.TrimSpace(env.Notice) == transcript.CompactNoticeLabel):
		if env.NoticeKind == eventstream.NoticeKindCompact && env.EventID != "" {
			return m.duplicateCompactCheckpoint(env.EventID)
		}
		source = compactNoticeSourceTransient
	default:
		return false
	}
	turnID := strings.TrimSpace(env.TurnID)
	if turnID == "" {
		return false
	}
	key := strings.TrimSpace(env.SessionID) + "\x00" + turnID
	if m.compactNoticePair.key != key {
		m.compactNoticePair = compactNoticePairState{key: key}
	}
	switch source {
	case compactNoticeSourceCanonical:
		if m.compactNoticePair.transientUnmatched > 0 {
			m.compactNoticePair.transientUnmatched--
			return true
		}
		m.compactNoticePair.canonicalUnmatched++
	case compactNoticeSourceTransient:
		if env.Position != nil && env.Position.Transient != nil {
			pos := *env.Position.Transient
			last := m.compactNoticePair.lastTransient
			if pos.Generation == last.Generation && pos.Sequence <= last.Sequence {
				return true
			}
			m.compactNoticePair.lastTransient = pos
		}
		if m.compactNoticePair.canonicalUnmatched > 0 {
			m.compactNoticePair.canonicalUnmatched--
			return true
		}
		m.compactNoticePair.transientUnmatched++
	}
	return false
}

func (m *Model) duplicateCompactCheckpoint(id string) bool {
	if id == "" {
		return false
	}
	if _, seen := m.seenCompactCheckpoints[id]; seen {
		return true
	}
	if m.seenCompactCheckpoints == nil {
		m.seenCompactCheckpoints = make(map[string]bool)
	}
	m.seenCompactCheckpoints[id] = false
	return false
}

func terminalLifecycleHasTranscriptIdentity(env eventstream.Envelope) bool {
	return strings.TrimSpace(env.SessionID) != "" ||
		strings.TrimSpace(env.ScopeID) != "" ||
		strings.TrimSpace(env.ParticipantID) != "" ||
		strings.TrimSpace(env.Actor) != ""
}

func (m *Model) appendEventStreamTranscriptText(text string) (tea.Model, tea.Cmd) {
	text = formatTranscriptNoticeText(text)
	if text == "" {
		return m, nil
	}
	block := NewTranscriptBlock(text, tuikit.DetectLineStyle(text))
	m.appendMainTranscriptBlock(block)
	m.hasCommittedLine = true
	m.lastCommittedStyle = block.Style
	m.syncViewportContent()
	return m, nil
}
