package tuiapp

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver"
)

type inputReceiptMsg struct{ result appserver.CommandResult }

// A lookup never grants dispatch permission, including after retention expiry.
func (m *Model) lookupInputReceipt(id string) tea.Cmd {
	client := m.cfg.InputReceipts
	if client == nil || id == "" {
		return nil
	}
	ctx := contextOrBackground(m.cfg.Context)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		receipt, err := client.Operation(ctx, id)
		if err != nil || receipt.OperationID != id || receipt.Outcome == appserver.OutcomeUnknown {
			return nil
		}
		return inputReceiptMsg{result: receipt}
	}
}

type localCommandRoutedMsg string

func (m *Model) discardRoutedInput(id string) {
	for _, p := range m.pendingQueue {
		if p.operationID == id && id != "" {
			m.pendingQueue.removeLocalID(p.localID)
			m.removeLocalInput(id)
			m.syncViewportContent()
			return
		}
	}
}

// Admission releases capacity even when the Session feed lags or never
// delivers the applied event. Only unresolved sends can still change state.
func (m *Model) observeInputReceipt(r appserver.CommandResult) tea.Cmd {
	if r.OperationID == "" || (r.SessionID != "" && m.currentSessionID != "" && r.SessionID != m.currentSessionID) {
		return nil
	}
	if r.Outcome == appserver.OutcomeCommitted || r.Outcome == appserver.OutcomeAccepted {
		if r.Target.TurnID != "" {
			m.confirmInput(r.OperationID, r.Target.TurnID)
		}
		return nil
	}
	for i := range m.pendingQueue {
		p := &m.pendingQueue[i]
		if p.operationID != r.OperationID || p.state < pendingPromptDispatched {
			continue
		}
		switch r.Outcome {
		case appserver.OutcomeRejected, appserver.OutcomeConflicted:
			m.handleFailedSubmission(Submission{localID: p.localID, OperationID: p.operationID}, r.Outcome)
			m.ensureViewportLayout()
			m.syncViewportContent()
		case appserver.OutcomeUnknown:
			p.state = pendingPromptUnknown
			return m.lookupInputReceipt(r.OperationID)
		}
		break
	}
	return nil
}

// Only committed history can retire a send. Return the matched local blocks
// for callers that prepend a page instead of replacing the document.
func (m *Model) reconcileUserInputs(history *Document) []string {
	var matched []string
	for _, b := range history.Blocks() {
		user, ok := b.(*UserNarrativeBlock)
		if !ok || user.operationID == "" {
			continue
		}
		if local := m.confirmInput(user.operationID, user.inputTurnID); local != nil {
			local.awaitingEcho = false
			matched = append(matched, user.operationID)
		}
	}
	return matched
}

// Preserve submission order across a same-session rebuild, including sends
// that have left the queue but have no applied event in either view.
func (m *Model) localInputsMissingFromHistory(history *Document) []*UserNarrativeBlock {
	m.reconcileUserInputs(history)
	var local []*UserNarrativeBlock
	for _, block := range m.doc.Blocks() {
		if user, ok := block.(*UserNarrativeBlock); ok && user.awaitingEcho {
			local = append(local, user)
		}
	}
	return local
}

func (m *Model) restoreLocalInputs(local []*UserNarrativeBlock) {
	for _, block := range local {
		m.appendUserNarrativeBlock(block)
	}
	// A saved Session draft may contain unresolved sends without a mounted block.
	for _, input := range m.pendingQueue {
		if m.localInput(input.operationID) != nil {
			continue
		}
		if block := input.localInputBlock(); block != nil {
			m.appendUserNarrativeBlock(block)
		}
	}
}

func (m *Model) handleFailedSubmission(submission Submission, outcome appserver.Outcome) {
	if outcome != appserver.OutcomeRejected && outcome != appserver.OutcomeConflicted {
		m.observeInputReceipt(appserver.CommandResult{OperationID: submission.OperationID, Outcome: appserver.OutcomeUnknown})
		return
	}
	for _, p := range m.pendingQueue {
		if p.localID == submission.localID && p.operationID != submission.OperationID {
			return
		}
	}
	pending, ok := m.pendingQueue.removeLocalID(submission.localID)
	if !ok {
		return
	}
	m.removeLocalInput(pending.operationID)
	// A new draft always wins. The rejected input remains in composer history.
	if m.textarea.Value() != "" || len(m.inputAttachments) != 0 {
		return
	}
	draft := pending.execLine
	if len(pending.attachments) == 0 && strings.TrimSpace(pending.displayLine) == draft {
		draft = pending.displayLine
	}
	m.restoreHistoryEntry(draft, attachmentsToInputAttachments(pending.attachments))
	m.syncTextareaChrome()
	m.clearInputOverlays()
}
