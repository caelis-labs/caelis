package tuiapp

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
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

// A preview is a viewport tail, so it cannot end the current assistant
// narrative or enter replay. Only the canonical echo renders as applied input.
func (p pendingPrompt) preview(ctx BlockRenderContext) []RenderedRow {
	text := firstNonEmpty(p.displayLine, p.execLine)
	prefix := "[pending] "
	if p.canDispatchAfterIdle() {
		prefix = "[queued] "
	}
	unconfirmed := p.state == pendingPromptUnknown || p.unconfirmed
	if unconfirmed {
		prefix = "[unconfirmed] "
	}
	if ctx.Width < displayColumns(prefix)+3 {
		prefix = "… "
		if unconfirmed {
			prefix = "? "
		}
	}
	return RenderTextWithContext(ctx, TextRenderRequest{
		Kind: TextUser, Mode: RenderPlain, Raw: tuikit.SanitizeLogText(text),
		Prefix: prefix, BlockID: "preview:" + p.operationID, LineStyle: tuikit.LineStyleUser,
	}).Rows
}

func (m *Model) discardCommandPreview(id string) {
	for _, p := range m.pendingQueue {
		if p.operationID == id && id != "" {
			m.pendingQueue.removeLocalID(p.localID)
			m.markViewportStructureDirty()
			m.syncViewportContent()
			return
		}
	}
}

// Receipt order is independent of the Session feed. A durable echo retires
// the intent, so a late acknowledgement cannot resurrect it.
func (m *Model) observeInputReceipt(r appserver.CommandResult) {
	if r.OperationID == "" || (r.SessionID != "" && m.currentSessionID != "" && r.SessionID != m.currentSessionID) {
		return
	}
	for i := range m.pendingQueue {
		p := &m.pendingQueue[i]
		if p.operationID != r.OperationID || p.state < pendingPromptDispatched {
			continue
		}
		switch r.Outcome {
		case appserver.OutcomeCommitted, appserver.OutcomeAccepted:
			if r.Target.TurnID == "" || (p.turnID != "" && r.Target.TurnID != p.turnID) {
				return
			}
			p.turnID = r.Target.TurnID
			p.state = pendingPromptAccepted
		case appserver.OutcomeRejected, appserver.OutcomeConflicted:
			if p.state == pendingPromptAccepted {
				return
			}
			m.handleFailedSubmission(Submission{localID: p.localID, OperationID: p.operationID}, r.Outcome)
			m.ensureViewportLayout()
		case appserver.OutcomeUnknown:
			if p.state == pendingPromptAccepted {
				return
			}
			p.state = pendingPromptUnknown
		default:
			return
		}
		m.markViewportStructureDirty()
		m.syncViewportContent()
		return
	}
}

// Reconcile only at the history swap. A failed private build must not
// consume visible submissions. An earlier page may also supply a missing echo.
func (m *Model) reconcileUserInputs() {
	if len(m.pendingQueue) == 0 {
		return
	}
	for _, b := range m.doc.Blocks() {
		if user, ok := b.(*UserNarrativeBlock); ok && m.pendingQueue.matchGatewayEcho(user.operationID, user.inputTurnID) {
			m.markViewportStructureDirty()
		}
	}
}

func (m *Model) handleFailedSubmission(submission Submission, outcome appserver.Outcome) {
	if outcome != appserver.OutcomeRejected && outcome != appserver.OutcomeConflicted {
		m.observeInputReceipt(appserver.CommandResult{OperationID: submission.OperationID, Outcome: appserver.OutcomeUnknown})
		return
	}
	for _, p := range m.pendingQueue {
		if p.localID == submission.localID && (p.operationID != submission.OperationID || p.state == pendingPromptAccepted) {
			return
		}
	}
	pending, ok := m.pendingQueue.removeLocalID(submission.localID)
	if !ok {
		return
	}
	m.markViewportStructureDirty()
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
