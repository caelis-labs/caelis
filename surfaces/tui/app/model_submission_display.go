package tuiapp

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

// Control commands (especially credential and plugin wizards) must never
// enter the raw transcript. Dynamic commands are resolved asynchronously.
func (m *Model) tracksPromptOperation(line string) bool {
	switch slashCommandName(line) {
	case "connect", "plugin":
		return false
	}
	return !m.isConfiguredSlashControlLine(line)
}

// slashCommandEcho selects the transcript text for commands that complete in
// the TUI. Prompt input has its own operation ID.
func (m *Model) slashCommandEcho(execLine, displayLine string) string {
	name, _, _, ok := controlprompt.ParseSlash(execLine)
	if !ok || !m.isCommandAvailable(name) {
		return ""
	}
	switch name {
	case "help", "status", "doctor", "model", "compact", "disconnect":
		if _, known := controlprompt.Lookup(name); known {
			return firstNonEmpty(displayLine, execLine)
		}
	case "connect", "plugin":
		// Credentials, wizard payloads, and plugin sources can contain secrets.
		return "/" + name
	}
	return ""
}

type localSlashEchoMsg string

func (m *Model) appendLocalSlashEcho(text string, at time.Time) {
	m.appendUserNarrativeBlock(NewUserNarrativeBlock(text))
	m.runningHintTracker.setFocus(runningPhaseCommand, "", "slash-command", at)
	m.refreshRunningActivity()
}

// appendUserNarrativeBlock appends a user line to the transcript.
func (m *Model) appendUserNarrativeBlock(block *UserNarrativeBlock) {
	if renderableTextHasContent(block.Raw) {
		blocks := m.doc.Blocks()
		for index := len(blocks) - 1; index >= 0; index-- {
			if _, previousUser := blocks[index].(*UserNarrativeBlock); previousUser {
				break
			}
			if turn, ok := blocks[index].(*MainACPTurnBlock); ok && !turn.followedByUser {
				turn.followedByUser = true
				m.markViewportBlockDirty(turn.BlockID())
			}
		}
	}
	m.mainTimelineBarrier()
	userLine := userNarrativePrefix + block.Raw
	block.spacerID = ""
	if m.hasCommittedLine {
		block.spacerID = m.insertSpacing(tuikit.LineStyleUser, userLine)
	}
	m.appendMainTranscriptBlock(block)
	m.lastCommittedStyle = tuikit.LineStyleUser
	m.lastCommittedRaw = userLine
	m.hasCommittedLine = true
}

type gatewayUserEchoOptions struct {
	displayLine string
	appendLine  string
	event       TranscriptEvent
}

// userNarrativeBlockID binds a finalized user event to its document block.
// Event identity survives replay and replacement; text is never an identity.
// Unidentified notifications are separate messages, not guesses at retransmits.
func userNarrativeBlockID(event TranscriptEvent) string {
	if id := strings.TrimSpace(event.SourceEventID); id != "" {
		return fmt.Sprintf("user:event:%q:%q:%q", event.Scope, event.ScopeID, id)
	}
	if id := strings.TrimSpace(event.SourceProjectionID); id != "" {
		return fmt.Sprintf("user:projection:%q:%q:%q", event.Scope, event.ScopeID, id)
	}
	if id := event.MessageID; id != "" {
		return fmt.Sprintf("user:message:%q:%q:%q:%q", event.Scope, event.ScopeID, event.TurnID, id)
	}
	return ""
}

const localInputPrefix = "user:local:"

func localInputBlockID(operationID string) string {
	return localInputPrefix + operationID
}

// Idle slash input waits for Control routing. During a Turn, configured
// commands have already been filtered out before admission.
// Ordinary prompts keep the local text even if the Host rewrites the echo.
func (p pendingPrompt) localInputBlock() *UserNarrativeBlock {
	if p.operationID == "" || (p.initial && slashCommandName(p.execLine) != "") {
		return nil
	}
	block := NewUserNarrativeBlock(tuikit.SanitizeLogText(firstNonEmpty(p.displayLine, p.execLine)))
	block.id = localInputBlockID(p.operationID)
	block.awaitingEcho = true
	return block
}

func (m *Model) commitLocalInput(p pendingPrompt) tea.Cmd {
	block := p.localInputBlock()
	if block == nil {
		return nil
	}
	// Earlier stream fragments belong before the local user barrier.
	cmd := tea.Batch(m.drainPendingRenderEvents(time.Now()), m.flushPendingLogChunks())
	m.flushStream()
	m.appendUserNarrativeBlock(block)
	m.markViewportStructureDirty()
	return cmd
}

func (m *Model) removeLocalInput(operationID string) {
	block := m.localInput(operationID)
	if block == nil {
		return
	}
	m.doc.Remove(block.BlockID())
	if block.spacerID != "" {
		m.doc.Remove(block.spacerID)
	}
	m.refreshHistoryTailState()
	m.markViewportStructureDirty()
}

func (m *Model) localInput(operationID string) *UserNarrativeBlock {
	id := localInputBlockID(operationID)
	if _, exists := m.doc.index[id]; !exists {
		return nil
	}
	local, _ := m.doc.Find(id).(*UserNarrativeBlock)
	return local
}

// The first confirmation releases the send slot. Later applied events can
// still find the original display block without retaining a second queue.
func (m *Model) confirmInput(operationID, turnID string) *UserNarrativeBlock {
	if operationID == "" {
		return nil
	}
	local := m.localInput(operationID)
	if m.pendingQueue.retireDispatched(operationID, turnID) && local != nil {
		local.operationID, local.inputTurnID = operationID, turnID
	}
	if local == nil || local.operationID != operationID || local.inputTurnID != turnID {
		return nil
	}
	return local
}

func (m *Model) applyGatewayUserEcho(opts gatewayUserEchoOptions) tea.Model {
	displayLine := strings.TrimSpace(opts.displayLine)
	operationID := ""
	if (opts.event.Scope == ACPProjectionMain || opts.event.Scope == ACPProjectionParticipant) && opts.event.InputStatus == "applied" && (m.currentSessionID == "" || opts.event.SessionID == m.currentSessionID) {
		operationID = opts.event.InputOperationID
		if local := m.confirmInput(operationID, opts.event.TurnID); local != nil {
			local.awaitingEcho = false
			return m
		}
	}
	messageKey := ""
	if id := opts.event.MessageID; id != "" {
		messageKey = fmt.Sprintf("%q:%q:%q:%q", opts.event.Scope, opts.event.ScopeID, opts.event.TurnID, id)
	}
	if messageKey != "" {
		for _, item := range m.doc.Blocks() {
			block, ok := item.(*UserNarrativeBlock)
			if !ok || block.observedMessage != messageKey || (!opts.event.Replacement && !block.observedReplacement) {
				continue
			}
			if operationID != "" {
				block.operationID, block.inputTurnID = operationID, opts.event.TurnID
			}
			if opts.event.Replacement {
				block.Raw = displayLine
			} else {
				line := opts.displayLine
				if opts.appendLine != "" {
					line = opts.appendLine
				}
				block.Raw += line
			}
			block.observedReplacement = true
			m.markViewportBlockDirty(block.BlockID())
			m.ensureViewportLayout()
			m.syncViewportContent()
			return m
		}
	}
	if displayLine == "" && !opts.event.Replacement {
		return m
	}
	blockID := userNarrativeBlockID(opts.event)
	if operationID != "" {
		// The same applied input can arrive in a new projection on replay.
		blockID = fmt.Sprintf("user:input:%q:%q:%q:%q", opts.event.Scope, opts.event.SessionID, opts.event.TurnID, operationID)
	}
	if blockID != "" {
		if _, exists := m.doc.index[blockID]; exists {
			return m
		}
	}
	block := NewUserNarrativeBlock(displayLine)
	block.operationID = operationID
	block.inputTurnID = opts.event.TurnID
	block.observedMessage = messageKey
	block.observedReplacement = opts.event.Replacement
	if blockID != "" {
		block.id = blockID
	}
	m.appendUserNarrativeBlock(block)
	m.ensureViewportLayout()
	m.syncViewportContent()
	return m
}

func (m *Model) displayLineWithAttachments(line string) string {
	return m.displayLineWithInputAttachments(line, m.inputAttachments)
}

func (m *Model) displayLineWithInputAttachments(line string, attachments []inputAttachment) string {
	return composeDisplayWithToken(line, attachments, func(item inputAttachment, imageIndex int) string {
		return strings.TrimSpace(attachmentDisplayToken(item, imageIndex))
	})
}

func (m *Model) shouldUseTextareaVerticalNavigation(direction int) bool {
	if m.turnRunning() {
		return false
	}
	if strings.TrimSpace(m.textarea.Value()) == "" {
		return false
	}
	lineInfo := m.textarea.LineInfo()
	if m.textarea.LineCount() <= 1 && lineInfo.Height <= 1 {
		return false
	}
	switch {
	case direction < 0:
		return m.textarea.Line() > 0 || lineInfo.RowOffset > 0
	case direction > 0:
		return m.textarea.Line() < m.textarea.LineCount()-1 || lineInfo.RowOffset+1 < lineInfo.Height
	default:
		return false
	}
}

func (m *Model) userTurnDividerLabel() string {
	if m.liveTurn.HasLastDuration {
		return formatTurnDuration(m.liveTurn.LastDuration)
	}
	return ""
}

func formatTurnDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	minutes := int(d / time.Minute)
	seconds := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", minutes, seconds)
}

func centeredDivider(width int, label string) string {
	if width <= 0 {
		return ""
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return strings.Repeat("─", width)
	}
	label = " " + label + " "
	labelWidth := displayColumns(label)
	if labelWidth >= width {
		return label
	}
	remaining := width - labelWidth
	left := remaining / 2
	right := remaining - left
	if left < 2 {
		left = 2
	}
	if right < 2 {
		right = 2
	}
	return strings.Repeat("─", left) + label + strings.Repeat("─", right)
}

func (m *Model) tryOpenSlashArgPicker(line string) (bool, tea.Cmd) {
	text := strings.TrimSpace(line)
	if text == "/resume" {
		if !m.isCommandAvailable("resume") {
			return false, nil
		}
		m.clearSessionSelectionCommand(line)
		return true, m.openSessionPicker()
	}
	if strings.HasPrefix(text, "/") && !strings.Contains(text, " ") {
		cmd := strings.TrimPrefix(text, "/")
		if !m.isCommandAvailable(cmd) {
			return false, nil
		}
		// Check registered wizards first, then well-known simple commands.
		if _, config := m.acpConfigCommand(cmd); config || m.findWizard(cmd) != nil || slashCommandCanOpenArgPicker(cmd) {
			loadCmd := m.openSlashArgPicker(cmd)
			return m.slashArgActive, loadCmd
		}
	}
	return false, nil
}

func slashCommandCanOpenArgPicker(command string) bool {
	spec, ok := controlprompt.Lookup(command)
	if !ok {
		return false
	}
	return len(spec.ArgCandidates) > 0 || spec.DynamicCompleter
}

func isViewportEndKey(msg tea.KeyMsg) bool {
	press, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return false
	}
	key := tea.Key(press)
	return key.Code == tea.KeyEnd && key.Mod == 0
}
