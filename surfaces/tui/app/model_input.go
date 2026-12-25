package tuiapp

import (
	"context"
	"errors"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/google/uuid"

	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

func (m *Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	m.welcomeMouse = nil
	if m.sessionPicker != nil {
		return m, m.handleSessionPickerMouse(msg)
	}
	if m.themePicker != nil && m.activePrompt == m.themePicker.prompt {
		return m, m.handleThemePickerMouse(msg)
	}
	if m.wizardOverlay != nil && (m.activePrompt == nil || m.isWizardAuthChoice()) {
		return m, m.handleWizardOverlayMouse(msg)
	}
	m.updatePaneChromeHover(msg)
	if handled, cmd := m.handleSubagentOverlayMouse(msg); handled {
		return m, cmd
	}
	if handled, cmd := m.handlePaneDivider(msg); handled {
		return m, cmd
	}
	if handled, cmd := m.handleSubagentOutputOverlayMouse(msg); handled {
		return m, cmd
	}

	switch typed := msg.(type) {
	case tea.MouseWheelMsg:
		if m.btwOverlay != nil {
			mouse := typed.Mouse()
			switch mouse.Button {
			case tea.MouseWheelUp:
				m.scrollBTW(-1)
				return m, nil
			case tea.MouseWheelDown:
				m.scrollBTW(1)
				return m, nil
			}
		}
		if handled, cmd := m.handleCompletionMouseWheel(typed.Mouse()); handled {
			return m, cmd
		}
		if m.selecting {
			return m, m.handleViewportSelectionWheel(typed.Mouse())
		}
		if handled, cmd := m.handleInputAreaWheel(typed.Mouse()); handled {
			return m, cmd
		}
		if handled, changed := m.tryScrollPanelAtMouse(typed.Mouse()); handled {
			if changed {
				m.materializeViewportContentIfStale()
				offset := m.viewportVisibleOffset()
				keepFollowState := m.viewportFollowState
				m.syncViewportContent()
				maxOffset := m.viewportMaxOffset()
				if offset > maxOffset {
					offset = maxOffset
				}
				if !m.viewportContentStale {
					m.viewport.SetYOffset(offset)
				}
				m.setViewportFollowState(keepFollowState)
			}
			if changed {
				return m, m.ensureScrollbarTick()
			}
			return m, nil
		}
		var cmd tea.Cmd
		wasFollowTail := m.isViewportFollowTail()
		m.materializeViewportContentIfStale()
		m.viewport, cmd = m.viewport.Update(msg)
		m.refreshViewportFollowStateFromOffset()
		if typed.Mouse().Button == tea.MouseWheelUp {
			m.demandEarlierHistory("")
		}
		var resumeCmd tea.Cmd
		if m.isViewportFollowTail() && m.offscreenViewportDirty {
			m.syncViewportContent()
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		} else if !wasFollowTail && m.isViewportFollowTail() {
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		}
		return m, tea.Batch(cmd, m.touchViewportScrollbar(), resumeCmd)
	case tea.MouseClickMsg:
		mouse := typed.Mouse()
		if handled, cmd := m.handleCompletionMousePress(mouse); handled {
			return m, cmd
		}
		if mouse.Button == tea.MouseLeft {
			if handled, cmd := m.beginScrollbarDrag(mouse); handled {
				return m, cmd
			}
		}
		if handled, cmd := m.handleInputAreaMouse(mouse, mousePhasePress); handled {
			return m, cmd
		}
		if handled, cmd := m.handleSubagentRosterFooterMouse(mouse, mousePhasePress); handled {
			return m, cmd
		}
		if handled, cmd := m.handleFixedAreaMouse(mouse, mousePhasePress); handled {
			return m, cmd
		}
		return m, m.handleViewportMousePress(mouse)
	case tea.MouseMotionMsg:
		mouse := typed.Mouse()
		if m.scrollbarDrag.active {
			return m, m.updateScrollbarDrag(mouse)
		}
		if handled, cmd := m.handleCompletionMouseMotion(mouse); handled {
			return m, cmd
		}
		if cmd := m.hoverScrollbarAtMouse(mouse); cmd != nil {
			return m, cmd
		}
		if handled, cmd := m.handleInputAreaMouse(mouse, mousePhaseMotion); handled {
			return m, cmd
		}
		if handled, cmd := m.handleSubagentRosterFooterMouse(mouse, mousePhaseMotion); handled {
			return m, cmd
		}
		if handled, cmd := m.handleFixedAreaMouse(mouse, mousePhaseMotion); handled {
			return m, cmd
		}
		return m, m.handleViewportMouseMotion(mouse)
	case tea.MouseReleaseMsg:
		mouse := typed.Mouse()
		if m.scrollbarDrag.active {
			cmd := m.updateScrollbarDrag(mouse)
			m.endScrollbarDrag()
			return m, cmd
		}
		if handled, cmd := m.handleCompletionMouseRelease(mouse); handled {
			return m, cmd
		}
		if handled, cmd := m.handleInputAreaMouse(mouse, mousePhaseRelease); handled {
			return m, cmd
		}
		if handled, cmd := m.handleSubagentRosterFooterMouse(mouse, mousePhaseRelease); handled {
			return m, cmd
		}
		if handled, cmd := m.handleFixedAreaMouse(mouse, mousePhaseRelease); handled {
			return m, cmd
		}
		return m, m.handleViewportMouseRelease(mouse)
	default:
		return m, nil
	}
}

func (m *Model) handleInputAreaWheel(mouse tea.Mouse) (bool, tea.Cmd) {
	if m == nil || m.activePrompt != nil {
		return false, nil
	}
	if !m.mouseInInputArea(mouse) {
		return false, nil
	}
	delta := 0
	switch mouse.Button {
	case tea.MouseWheelUp:
		delta = -1
	case tea.MouseWheelDown:
		delta = 1
	default:
		return false, nil
	}
	m.scrollComposerInputBy(delta)
	return true, nil
}

func (m *Model) mouseInInputArea(mouse tea.Mouse) bool {
	startY, height, ok := m.inputAreaBounds()
	if !ok || height <= 0 {
		return false
	}
	y := m.screenYToFrameY(mouse.Y)
	if y < startY || y >= startY+height {
		return false
	}
	outer := m.composerOuterInset()
	left := m.mainColumnX() + outer
	right := m.mainColumnX() + m.fixedRowWidth() - outer
	return mouse.X >= left && mouse.X < right
}

func (m *Model) scrollComposerInputBy(delta int) bool {
	if m == nil || delta == 0 {
		return false
	}
	snapshot := m.composeInputLayout()
	if snapshot.layout.totalRows <= maxInputBarRows {
		return false
	}
	targetLine := snapshot.layout.cursorRow + delta
	if targetLine < 0 {
		targetLine = 0
	}
	if targetLine >= snapshot.layout.totalRows {
		targetLine = snapshot.layout.totalRows - 1
	}
	if targetLine == snapshot.layout.cursorRow {
		return false
	}
	targetPoint := textSelectionPoint{
		line: targetLine,
		col:  snapshot.promptWidth + snapshot.layout.cursorCol,
	}
	targetIndex := snapshot.textareaIndexFromPoint(targetPoint)
	if targetIndex == m.textareaCursorIndex() {
		return false
	}
	m.moveTextareaCursorToIndex(targetIndex)
	m.syncInputFromTextareaAndFollow()
	return true
}

func (m *Model) tryScrollPanelAtMouse(mouse tea.Mouse) (handled bool, changed bool) {
	contentLine, ok := m.contentLineAtViewportY(mouse.Y)
	if !ok {
		return false, false
	}
	blockID := strings.TrimSpace(m.viewportBlockIDs[contentLine])
	if blockID == "" {
		return false, false
	}
	delta := 0
	switch mouse.Button {
	case tea.MouseWheelUp:
		delta = -1
	case tea.MouseWheelDown:
		delta = 1
	default:
		return false, false
	}
	ctx := m.blockRenderContext(maxInt(1, m.viewport.Width()))
	token := ""
	if contentLine >= 0 && contentLine < len(m.viewportClickTokens) {
		token = strings.TrimSpace(m.viewportClickTokens[contentLine])
	}
	switch block := m.doc.Find(blockID).(type) {
	case *MainACPTurnBlock:
		callID, ok := strings.CutPrefix(token, "acp_tool_panel_scroll:")
		if !ok || !block.CanScrollToolPanel(callID, delta, ctx) {
			return false, false
		}
		changed = block.ScrollToolPanel(callID, delta, ctx)
		if changed {
			m.markViewportBlockDirty(block.BlockID())
		}
		return true, changed
	case *ParticipantTurnBlock:
		callID, ok := strings.CutPrefix(token, "acp_tool_panel_scroll:")
		if !ok || !block.CanScrollToolPanel(callID, delta, ctx) {
			return false, false
		}
		changed = block.ScrollToolPanel(callID, delta, ctx)
		if changed {
			m.markViewportBlockDirty(block.BlockID())
		}
		return true, changed
	default:
		return false, false
	}
}

type mousePhase int

const (
	mousePhasePress mousePhase = iota
	mousePhaseMotion
	mousePhaseRelease
)

func (m *Model) handleViewportMousePress(mouse tea.Mouse) tea.Cmd {
	if mouse.Button != tea.MouseLeft {
		return nil
	}
	m.clearInputSelection()
	m.clearFixedSelection()
	point, ok := m.mousePointToContentPoint(mouse.X, mouse.Y, false)
	if !ok {
		return nil
	}
	m.materializeViewportContentIfStale()
	m.selecting = true
	m.selectionStart = point
	m.selectionEnd = point
	m.enterViewportSelecting()
	m.bumpViewportSelectionVersion()
	return nil
}

func (m *Model) handleViewportMouseMotion(mouse tea.Mouse) tea.Cmd {
	if !m.selecting {
		if mouse.Button == tea.MouseNone && m.hasWelcomeCard() {
			m.welcomeMouse = &mouse
		}
		return nil
	}
	m.selectionAutoScroll.mouse = mouse
	cmd := m.updateViewportSelectionAutoScroll(mouse)
	point, ok := m.mousePointToContentPoint(mouse.X, mouse.Y, true)
	if !ok {
		return cmd
	}
	if m.selectionEnd == point {
		return cmd
	}
	m.selectionEnd = point
	m.bumpViewportSelectionVersion()
	return cmd
}

func (m *Model) handleViewportMouseRelease(mouse tea.Mouse) tea.Cmd {
	if !m.selecting {
		return nil
	}
	// X10 mouse reporting does not preserve the released button and Bubble Tea
	// surfaces that release as MouseNone. A selection can only start from a
	// left-button press, so accept that compatibility form while still
	// rejecting explicit non-left releases.
	if mouse.Button != tea.MouseLeft && mouse.Button != tea.MouseNone {
		m.cancelSelectionAutoScroll()
		m.selecting = false
		m.clearSelection()
		return nil
	}
	m.cancelSelectionAutoScroll()
	point, ok := m.mousePointToContentPoint(mouse.X, mouse.Y, true)
	if ok {
		m.selectionEnd = point
	}
	hadSelectionRange := m.hasSelectionRange()
	m.selecting = false
	if !hadSelectionRange {
		// No text selected — treat as a click; check for panel toggles or welcome actions.
		cmd := m.tryHandleViewportClick(mouse)
		m.clearSelection()
		return cmd
	}
	text := m.selectionText()
	if text == "" {
		m.clearSelection()
		return nil
	}
	// Copy selected text, then immediately clear selection so the viewport
	// returns to styled content.  Keeping the viewport stuck in plain-text
	// mode after copy can trigger CJK display artifacts in bubbletea's
	// diff-based renderer when the styled↔plain content transition is large.
	cmd := m.copySelectionToClipboard(text)
	m.clearSelection()
	return cmd
}

func (m *Model) tryHandleViewportClick(mouse tea.Mouse) tea.Cmd {
	contentLine, ok := m.contentLineAtViewportY(mouse.Y)
	if !ok {
		return nil
	}
	bid := m.viewportBlockIDs[contentLine]
	if bid == "" {
		return nil
	}
	if token := m.viewportClickTokenAt(contentLine, mouse); token != "" {
		if messageCallID, ok := strings.CutPrefix(token, agentMessageTargetOverlayTokenPrefix); ok {
			if m.openSubagentOutputOverlayForMessage(bid, messageCallID) {
				m.syncViewportContent()
			}
			return nil
		}
		if m.tryToggleFoldToken(bid, token) {
			m.syncViewportContent()
			return nil
		}
		if m.selectionStart.line == contentLine {
			if action, ok := m.welcomeActionAt(m.selectionStart); ok && action.token == token {
				_, cmd := m.submitInteractiveLine(action.command, action.command, nil)
				return cmd
			}
		}
	}
	return nil
}

// viewportClickTokenAt resolves one viewport line's hit target for the click
// column. A row's bounded target only fires inside its span; the row's second
// target owns the remaining columns, so one line can carry peer navigation and
// its own expand/collapse action.
func (m *Model) viewportClickTokenAt(line int, mouse tea.Mouse) string {
	if m == nil || line < 0 || line >= len(m.viewportClickTokens) {
		return ""
	}
	token := strings.TrimSpace(m.viewportClickTokens[line])
	alt := ""
	if line < len(m.viewportClickAltTokens) {
		alt = strings.TrimSpace(m.viewportClickAltTokens[line])
	}
	if alt == "" || line >= len(m.viewportClickBounds) {
		return token
	}
	bounds := m.viewportClickBounds[line]
	if !bounds.valid() {
		return token
	}
	point, ok := m.mousePointToContentPoint(mouse.X, mouse.Y, false)
	if !ok || (point.col >= bounds.start && point.col < bounds.end) {
		return token
	}
	return alt
}

func (m *Model) handleInputAreaMouse(mouse tea.Mouse, phase mousePhase) (bool, tea.Cmd) {
	if m.activePrompt != nil {
		return false, nil
	}
	if mouse.Button != tea.MouseLeft && phase == mousePhasePress {
		return false, nil
	}
	switch phase {
	case mousePhasePress:
		point, ok := m.inputGlobalPointFromMouse(mouse, false)
		if !ok || mouse.Button != tea.MouseLeft {
			return false, nil
		}
		snapshot := m.composeInputLayout()
		m.cancelSelectionAutoScroll()
		m.clearSelection()
		m.clearFixedSelection()
		m.inputSelecting = true
		m.inputSelectionStart = point
		m.inputSelectionEnd = point

		m.moveTextareaCursorToIndex(snapshot.textareaIndexFromPoint(point))
		m.syncInputFromTextarea()
		return true, nil
	case mousePhaseMotion:
		if !m.inputSelecting {
			return false, nil
		}
		m.selectionAutoScroll.mouse = mouse
		cmd := m.updateInputSelectionAutoScroll(mouse)
		point, ok := m.inputGlobalPointFromMouse(mouse, true)
		if !ok {
			return true, cmd
		}
		snapshot := m.composeInputLayout()
		m.moveTextareaCursorToIndex(snapshot.textareaIndexFromPoint(point))
		m.syncInputFromTextarea()
		refreshed := m.buildComposeInputLayout()
		m.ensureComposerRowOffsetForCursor(refreshed.layout.cursorRow, refreshed.layout.totalRows)
		if point, ok = m.inputGlobalPointFromMouse(mouse, true); !ok {
			return true, cmd
		}
		if m.inputSelectionEnd == point {
			return true, cmd
		}
		m.inputSelectionEnd = point
		return true, cmd
	case mousePhaseRelease:
		if !m.inputSelecting {
			return false, nil
		}
		m.cancelSelectionAutoScroll()
		releaseSnapshot := m.buildComposeInputLayout()
		if point, mapOK := m.inputGlobalPointFromMouse(mouse, true); mapOK {
			m.inputSelectionEnd = point
		}
		m.inputSelecting = false
		allLines := releaseSnapshot.allPlainLines()
		start, end, ok := normalizedSelectionRange(m.inputSelectionStart, m.inputSelectionEnd, len(allLines))
		if !ok {
			m.clearInputSelection()
			return true, nil
		}
		start, end = releaseSnapshot.snapInputSelectionEndpoints(start, end)
		text := selectionTextFromInputLines(allLines, start, end, releaseSnapshot.promptWidth)
		m.clearInputSelection()
		if text == "" {
			return true, nil
		}
		return true, m.copySelectionToClipboard(text)
	}
	return false, nil
}

func (m *Model) handleFixedAreaMouse(mouse tea.Mouse, phase mousePhase) (bool, tea.Cmd) {
	if mouse.Button != tea.MouseLeft && phase == mousePhasePress {
		return false, nil
	}
	switch phase {
	case mousePhasePress:
		region, ok := m.fixedRegionAt(mouse.Y)
		if !ok || mouse.Button != tea.MouseLeft {
			return false, nil
		}
		point, ok := m.fixedRowPoint(region, mouse.X, false)
		if !ok {
			return false, nil
		}
		m.clearSelection()
		m.clearInputSelection()
		m.fixedSelecting = true
		m.fixedSelectionArea = region.area
		m.fixedSelectionStart = point
		m.fixedSelectionEnd = point
		return true, nil
	case mousePhaseMotion:
		if !m.fixedSelecting || m.fixedSelectionArea == fixedSelectionNone {
			return false, nil
		}
		region, ok := m.fixedRegionAt(mouse.Y)
		if !ok || region.area != m.fixedSelectionArea {
			return false, nil
		}
		point, ok := m.fixedRowPoint(region, mouse.X, true)
		if !ok {
			return false, nil
		}
		if m.fixedSelectionEnd == point {
			return true, nil
		}
		m.fixedSelectionEnd = point
		return true, nil
	case mousePhaseRelease:
		if !m.fixedSelecting {
			return false, nil
		}
		if region, ok := m.fixedRegionAt(mouse.Y); ok && region.area == m.fixedSelectionArea {
			if point, ok := m.fixedRowPoint(region, mouse.X, true); ok {
				m.fixedSelectionEnd = point
			}
		}
		m.fixedSelecting = false
		text := m.fixedSelectionText()
		if text == "" {
			m.clearFixedSelection()
			return true, nil
		}
		return true, m.copySelectionToClipboard(text)
	}
	return false, nil
}

func (m *Model) copySelectionToClipboard(text string) tea.Cmd {
	writer := m.cfg.WriteClipboardText
	if writer == nil {
		writer = defaultWriteClipboardText
	}
	return func() tea.Msg {
		return clipboardCopyResultMsg{err: writer(text)}
	}
}

func (m *Model) handleClipboardCopyResult(msg clipboardCopyResultMsg) tea.Cmd {
	const copyHint = "selected text copied to clipboard"
	if msg.err != nil {
		return m.reportClipboardError("copy", msg.err)
	}
	return m.showHint(copyHint, hintOptions{
		priority:       HintPriorityNormal,
		clearOnMessage: true,
		clearAfter:     copyHintDuration,
	})
}

func (m *Model) reportClipboardError(action string, err error) tea.Cmd {
	errLine := compactString(strings.TrimSpace(action+": "+err.Error()), 180)
	if errLine == "" {
		errLine = "clipboard operation failed"
	}
	m.commitLine(errLine)
	m.syncViewportContent()
	return m.showHint(errLine, hintOptions{
		priority:       HintPriorityHigh,
		clearOnMessage: true,
		clearAfter:     copyHintDuration,
	})
}

// ---------------------------------------------------------------------------
// Key handling
// ---------------------------------------------------------------------------

func (m *Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(tea.KeyReleaseMsg); ok {
		return m, nil
	}
	if m.experimental != nil {
		return m, m.handleExperimentalKey(msg)
	}
	if m.activeCompletionKind() != completionNone {
		m.clearCompletionMouseState()
	}
	if handled, cmd := m.handleTerminalResponseGuardKey(msg); handled {
		return m, cmd
	}
	if m.wizardOverlay == nil && m.sessionPicker == nil && key.Matches(msg, m.keys.Update) {
		return m.handleUpdateKey()
	}
	if key.Matches(msg, m.keys.Quit) {
		m.cancelClipboardPaste()
		return m, m.requestSurfaceQuit()
	}
	m.ctrlCArmed = false
	m.lastCtrlCAt = time.Time{}
	if msg.String() == "ctrl+d" {
		m.quit = true
		return m, tea.Quit
	}
	if m.sessionPicker != nil {
		return m, m.handleSessionPickerKey(msg)
	}
	if m.wizardOverlay == nil && msg.String() == "ctrl+o" {
		return m, m.openSessionPicker()
	}
	if m.activePrompt != nil && m.activePrompt.approvalRequestID != "" && m.turnRunning() && key.Matches(msg, m.keys.Interrupt) {
		return m.requestRunningInterrupt()
	}
	// External prompt input takes priority.
	if m.activePrompt != nil {
		return m, m.handlePromptKey(msg)
	}
	if m.wizardOverlay != nil {
		return m, m.handleWizardOverlayKey(msg)
	}
	if m.subagentOverlay != nil {
		return m, m.handleSubagentOverlayKey(msg)
	}
	if m.btwOverlay != nil {
		return m.handleBTWOverlayKey(msg)
	}
	// Command palette overlay.
	if m.showPalette {
		return m, m.handlePaletteKey(msg)
	}
	if handled, cmd := m.handlePaneWorkspaceKey(msg); handled {
		return m, cmd
	}
	if m.subagentOutputOverlay != nil && (m.workspace.childFocused || !m.workspaceLayout().split) {
		return m, m.handleSubagentOutputOverlayKey(msg)
	}
	if m.paste != nil {
		if key.Matches(msg, m.keys.Back) {
			m.cancelClipboardPaste()
			return m, nil
		}
		if key.Matches(msg, m.keys.Send) {
			m.paste.send = true
			return m, nil
		}
	}
	if key.Matches(msg, m.keys.Back) && m.cancelDraftImage(nil) {
		return m, nil
	}
	m.refreshCompletionOverlaysBeforeAccept(msg)
	if handled, cmd := m.handleActiveCompletionKey(msg); handled {
		return m, cmd
	}
	if (m.turnRunning() || m.subagentRosterRunningCount() > 0) && key.Matches(msg, m.keys.Interrupt) {
		return m.requestRunningInterrupt()
	}
	m.clearInputSelection()
	if matchesModeKey(msg, m.keys.Mode) && m.cfg.ToggleMode != nil {
		hint, err := m.cfg.ToggleMode()
		if err != nil {
			return m, m.showHint(err.Error(), hintOptions{
				priority:       HintPriorityHigh,
				clearOnMessage: true,
				clearAfter:     copyHintDuration,
			})
		}
		if strings.TrimSpace(hint) == "" {
			hint = "mode updated"
		}
		hintCmd := m.showHint(hint, hintOptions{
			priority:       HintPriorityNormal,
			clearOnMessage: true,
			clearAfter:     copyHintDuration,
		})
		return m, tea.Batch(hintCmd, m.beginStatusRefreshCmd())
	}

	switch {
	case msg.String() == "left" && m.textarea.Value() == "" && len(m.inputAttachments) == 0:
		return m, m.openSessionPicker()
	case isViewportEndKey(msg) && (!m.isViewportFollowTail() || !m.viewport.AtBottom()):
		m.setViewportFollowState(viewportFollowTail)
		if m.offscreenViewportDirty || m.viewportSyncPending {
			m.syncViewportContent()
		}
		m.materializeViewportContentIfStale()
		m.viewport.GotoBottom()
		m.materializeVisibleViewport()
		return m, tea.Batch(m.touchViewportScrollbar(), m.resumeRunningAnimationIfNeeded())
	case key.Matches(msg, m.keys.HalfPageUp):
		m.materializeViewportContentIfStale()
		m.viewport.HalfPageUp()
		m.refreshViewportFollowStateFromOffset()
		m.demandEarlierHistory("")
		return m, m.touchViewportScrollbar()
	case key.Matches(msg, m.keys.HalfPageDown):
		wasFollowTail := m.isViewportFollowTail()
		m.materializeViewportContentIfStale()
		m.viewport.HalfPageDown()
		m.refreshViewportFollowStateFromOffset()
		var resumeCmd tea.Cmd
		if m.isViewportFollowTail() && m.offscreenViewportDirty {
			m.syncViewportContent()
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		} else if !wasFollowTail && m.isViewportFollowTail() {
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		}
		return m, tea.Batch(m.touchViewportScrollbar(), resumeCmd)
	case key.Matches(msg, m.keys.PageUp):
		m.materializeViewportContentIfStale()
		m.viewport.PageUp()
		m.refreshViewportFollowStateFromOffset()
		m.demandEarlierHistory("")
		return m, m.touchViewportScrollbar()
	case key.Matches(msg, m.keys.PageDown):
		wasFollowTail := m.isViewportFollowTail()
		m.materializeViewportContentIfStale()
		m.viewport.PageDown()
		m.refreshViewportFollowStateFromOffset()
		var resumeCmd tea.Cmd
		if m.isViewportFollowTail() && m.offscreenViewportDirty {
			m.syncViewportContent()
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		} else if !wasFollowTail && m.isViewportFollowTail() {
			resumeCmd = m.resumeRunningAnimationIfNeeded()
		}
		return m, tea.Batch(m.touchViewportScrollbar(), resumeCmd)

	case msg.String() == "ctrl+p":
		if m.turnRunning() {
			return m, nil
		}
		m.togglePalette()
		return m, m.paletteAnimationCmd()

	case key.Matches(msg, m.keys.Back):
		if m.turnRunning() {
			return m.requestRunningInterrupt()
		}
		m.clearInputOverlays()
		return m, nil

	case key.Matches(msg, m.keys.HistoryPrev):
		if m.shouldUseTextareaVerticalNavigation(-1) {
			var cmd tea.Cmd
			m.textarea, cmd = m.textarea.Update(msg)
			m.syncInputFromTextareaAndFollow()
			return m, cmd
		}
		if len(m.history) > 0 {
			val := m.textarea.Value()
			if m.historyIndex == -1 {
				m.historyDraft = val
				m.historyDraftAttachments = cloneInputAttachments(m.inputAttachments)
				m.historyIndex = len(m.history) - 1
			} else if m.historyIndex > 0 {
				m.historyIndex--
			}
			if m.historyIndex >= 0 && m.historyIndex < len(m.history) {
				m.restoreHistoryEntry(m.history[m.historyIndex], m.historyAttachments[m.historyIndex])
			}
		}
		return m, nil

	case key.Matches(msg, m.keys.HistoryNext):
		if m.shouldUseTextareaVerticalNavigation(1) {
			var cmd tea.Cmd
			m.textarea, cmd = m.textarea.Update(msg)
			m.syncInputFromTextareaAndFollow()
			return m, cmd
		}
		if m.historyIndex != -1 {
			if m.historyIndex < len(m.history)-1 {
				m.historyIndex++
				m.restoreHistoryEntry(m.history[m.historyIndex], m.historyAttachments[m.historyIndex])
			} else {
				m.historyIndex = -1
				m.restoreHistoryEntry(m.historyDraft, m.historyDraftAttachments)
				m.historyDraft = ""
				m.historyDraftAttachments = nil
			}
		}
		return m, nil

	case matchesInsertNewlineKey(msg, m.keys.InsertNewline):
		m.insertComposerText("\n")
		return m, m.requestCompletionRefresh()

	case key.Matches(msg, m.keys.Complete):
		val := m.textarea.Value()
		m.syncInputFromTextarea()
		switch {
		case len(m.mentionCandidates) > 0:
			m.applyMentionCompletion()
			m.syncTextareaFromInput()
		case m.hasMentionCompletionTarget():
			return m, m.requestMentionCompletion(0)
		case len(m.slashArgCandidates) > 0:
			cmd := m.applySlashArgCompletion()
			m.syncTextareaFromInput()
			if cmd != nil {
				return m, cmd
			}
		case len(m.slashCandidates) > 0:
			cmd := m.applySlashCommandCompletion()
			m.syncTextareaFromInput()
			if cmd != nil {
				return m, cmd
			}
		case strings.HasPrefix(strings.TrimSpace(val), "/") && !strings.Contains(strings.TrimSpace(val), " "):
			cmd := m.applySlashCommandCompletion()
			m.syncTextareaFromInput()
			if cmd != nil {
				return m, cmd
			}
		}
		return m, nil

	case key.Matches(msg, m.keys.Send):
		if m.mentionCompletionNeedsResolution() {
			return m, m.requestMentionCompletion(0)
		}
		execLine, displayLine, fileAttachments := m.prepareComposerSubmission()
		return m.submitInteractiveLine(execLine, displayLine, fileAttachments)

	case key.Matches(msg, m.keys.ImagePaste), key.Matches(msg, m.keys.TextPaste):
		return m, m.startClipboardPaste(msg, nil)

	default:
		// Forward to textarea for general text input (and arrow-key navigation).
		// Image/paste tokens are single sentinel runes in the value, so native
		// Left/Right/Backspace treat them as one character.
		before := m.textarea.Value()
		beforeCursor := m.textareaCursorIndex()
		var cmd tea.Cmd
		m.textarea, cmd = m.textarea.Update(msg)
		after := m.textarea.Value()
		if before != after {
			if after == "" {
				m.cancelClipboardPaste()
			}
			m.reconcileAttachmentsAfterEdit(before, after)
			m.syncBackendAttachments()
		}
		// Follow cursor for both edits and pure caret moves (arrows) so the
		// 4-row window stays pinned to the caret without click-to-place side effects.
		if before != after || m.textareaCursorIndex() != beforeCursor {
			m.syncInputFromTextareaAndFollow()
		} else {
			m.syncInputFromTextarea()
		}

		// Trigger @mention and slash overlays whenever the textarea value
		// actually changed. Relying on key metadata alone is not robust across
		// terminal protocols; under real PTY input some printable keys may not
		// populate msg.Key().Text even though the composer changed.
		if before != after {
			m.dropStaleMentionCandidates()
			if m.slashArgActive {
				m.dropStaleSlashArgCandidates()
			}
			m.refreshSlashCommands()
			return m, tea.Batch(cmd, m.requestSlashSkillCatalog(), m.requestCompletionRefresh(), m.refreshControllerSlashAtMenuOpen())
		}
		return m, cmd
	}
}

type terminalResponsePendingFlushMsg struct {
	seq uint64
}

type terminalResponseFragmentMatch int

const (
	terminalResponseNoMatch terminalResponseFragmentMatch = iota
	terminalResponsePrefix
	terminalResponseComplete
)

func (m *Model) handleTerminalResponseGuardKey(msg tea.KeyMsg) (bool, tea.Cmd) {
	if m == nil {
		return false, nil
	}
	if m.terminalResponseGuardUntil.IsZero() || time.Now().After(m.terminalResponseGuardUntil) {
		m.flushTerminalResponsePending()
		return false, nil
	}
	keyEvent := msg.Key()
	if keyEvent.Mod != 0 || keyEvent.Text == "" {
		m.flushTerminalResponsePending()
		return false, nil
	}
	text := keyEvent.Text
	if strings.TrimSpace(text) == "" {
		m.flushTerminalResponsePending()
		return false, nil
	}
	if containsControlByte(text) {
		m.clearTerminalResponsePending()
		return true, nil
	}

	if m.terminalResponsePending != "" {
		candidate := m.terminalResponsePending + text
		switch terminalResponseFragmentState(candidate) {
		case terminalResponseComplete:
			m.clearTerminalResponsePending()
			return true, nil
		case terminalResponsePrefix:
			m.terminalResponsePending = candidate
			return true, m.scheduleTerminalResponsePendingFlush()
		default:
			m.flushTerminalResponsePending()
			return false, nil
		}
	}

	switch terminalResponseFragmentState(text) {
	case terminalResponseComplete:
		m.clearTerminalResponsePending()
		return true, nil
	case terminalResponsePrefix:
		m.terminalResponsePending = text
		return true, m.scheduleTerminalResponsePendingFlush()
	default:
		return false, nil
	}
}

func (m *Model) handleTerminalResponsePendingFlush(msg terminalResponsePendingFlushMsg) (tea.Model, tea.Cmd) {
	if m == nil || msg.seq != m.terminalResponsePendingSeq || m.terminalResponsePending == "" {
		return m, nil
	}
	m.flushTerminalResponsePending()
	return m, m.requestCompletionRefresh()
}

func (m *Model) scheduleTerminalResponsePendingFlush() tea.Cmd {
	if m == nil {
		return nil
	}
	m.terminalResponsePendingSeq++
	seq := m.terminalResponsePendingSeq
	return tea.Tick(terminalResponsePendingFlushDelay, func(time.Time) tea.Msg {
		return terminalResponsePendingFlushMsg{seq: seq}
	})
}

func (m *Model) flushTerminalResponsePending() {
	if m == nil || m.terminalResponsePending == "" {
		return
	}
	pending := m.terminalResponsePending
	m.clearTerminalResponsePending()
	m.insertComposerText(pending)
}

func (m *Model) clearTerminalResponsePending() {
	if m == nil {
		return
	}
	if m.terminalResponsePending != "" {
		m.terminalResponsePending = ""
	}
	m.terminalResponsePendingSeq++
}

// containsControlByte reports whether s contains ESC (0x1B), CSI (0x9B), or OSC (0x9D).
// These are terminal control-introducing bytes; checking bytes avoids invalid-UTF-8 lint warnings.
func containsControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 0x1b, 0x9b, 0x9d:
			return true
		}
	}
	return false
}

func terminalResponseFragmentState(text string) terminalResponseFragmentMatch {
	text = strings.TrimSpace(text)
	if text == "" {
		return terminalResponseNoMatch
	}
	if containsControlByte(text) {
		return terminalResponseComplete
	}
	if isRepeatedDAZeroTail(text) {
		return terminalResponseComplete
	}
	if isRepeatedDAZeroTailPrefix(text) {
		return terminalResponsePrefix
	}
	if isPrefixedTerminalNumericReport(text, "c") {
		return terminalResponseComplete
	}
	if isPrefixedTerminalNumericReport(text, "u") {
		return terminalResponseComplete
	}
	if isPrefixedTerminalNumericReport(text, "$y") {
		return terminalResponseComplete
	}
	if isPrefixedTerminalNumericReportPrefix(text) {
		return terminalResponsePrefix
	}
	if state := terminalColorReportState(text); state != terminalResponseNoMatch {
		return state
	}
	return terminalResponseNoMatch
}

func isRepeatedDAZeroTail(text string) bool {
	if len(text) < 2 || len(text)%2 != 0 {
		return false
	}
	for i := 0; i < len(text); i += 2 {
		if text[i:i+2] != "0c" {
			return false
		}
	}
	return true
}

func isRepeatedDAZeroTailPrefix(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		switch i % 2 {
		case 0:
			if text[i] != '0' {
				return false
			}
		default:
			if text[i] != 'c' {
				return false
			}
		}
	}
	return len(text)%2 == 1
}

func isPrefixedTerminalNumericReport(text string, suffix string) bool {
	if text == "" || suffix == "" || !strings.HasSuffix(text, suffix) {
		return false
	}
	body := strings.TrimSuffix(text, suffix)
	if body == "" {
		return false
	}
	switch body[0] {
	case '?', '>', '=':
	default:
		return false
	}
	body = body[1:]
	if body == "" {
		return false
	}
	hasDigit := false
	for _, r := range body {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == ';':
		default:
			return false
		}
	}
	return hasDigit
}

func isPrefixedTerminalNumericReportPrefix(text string) bool {
	if text == "" {
		return false
	}
	switch text[0] {
	case '?', '>', '=':
	default:
		return false
	}
	body := text[1:]
	if body == "" {
		return true
	}
	hasDigit := false
	for idx, r := range body {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == ';':
		case r == '$' && hasDigit && idx == len(body)-1:
			return true
		default:
			return false
		}
	}
	return true
}

func terminalColorReportState(text string) terminalResponseFragmentMatch {
	lower := strings.ToLower(text)
	prefixes := []string{"10;rgb:", "11;rgb:", "12;rgb:"}
	for _, prefix := range prefixes {
		if strings.HasPrefix(prefix, lower) {
			return terminalResponsePrefix
		}
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		body := strings.TrimPrefix(lower, prefix)
		if body == "" {
			return terminalResponsePrefix
		}
		parts := strings.Split(body, "/")
		if len(parts) > 3 {
			return terminalResponseNoMatch
		}
		for _, part := range parts {
			if part == "" {
				return terminalResponsePrefix
			}
			for _, r := range part {
				if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
					return terminalResponseNoMatch
				}
			}
		}
		if len(parts) < 3 {
			return terminalResponsePrefix
		}
		if len(parts[0]) >= 2 && len(parts[0]) == len(parts[1]) && len(parts[1]) == len(parts[2]) {
			return terminalResponseComplete
		}
		return terminalResponsePrefix
	}
	return terminalResponseNoMatch
}

func (m *Model) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	if state := m.sessionPicker; state != nil {
		if state.editing {
			state.search(state.query + sessionPickerLabel(msg.Content))
		}
		return m, nil
	}
	if m.activePrompt != nil {
		return m, m.handlePromptPaste(msg)
	}
	if m.wizardOverlay != nil {
		return m, m.handleWizardOverlayPaste(msg)
	}
	if m.subagentOverlay != nil {
		return m, m.handleSubagentOverlayPaste(msg)
	}
	if m.isModelPickerSpeedStep() {
		return m, nil
	}
	if m.btwOverlay != nil {
		return m, nil
	}
	if state := m.subagentOutputOverlay; state != nil && m.workspace.childFocused {
		if m.workspace.resizing || m.workspace.dragging || state.menu != "" || m.showPalette {
			return m, nil
		}
		m.ensureSubagentEditor(state)
		state.editor.InsertString(normalizeClipboardText(msg.String()))
		state.reconcileEditorAttachments()
		return m, nil
	}
	text := normalizeClipboardText(msg.String())
	if text == "" {
		return m, nil
	}
	m.insertComposerTextOrCollapse(text)
	m.refreshSlashCommands()
	return m, tea.Batch(m.requestSlashSkillCatalog(), m.requestCompletionRefresh(), m.refreshControllerSlashAtMenuOpen())
}

func (m *Model) insertComposerText(text string) {
	if m == nil || text == "" {
		return
	}
	before := m.textarea.Value()
	m.textarea.InsertString(text)
	m.reconcileAttachmentsAfterEdit(before, m.textarea.Value())
	m.syncInputFromTextareaAndFollow()
}

func (m *Model) shouldFallbackTextPasteToImage(msg tea.KeyMsg) bool {
	if msg.String() != "ctrl+v" {
		return false
	}
	if strings.EqualFold(clipboardGOOS, "windows") {
		return true
	}
	return isWSL()
}

func (m *Model) submitLine(line string) (tea.Model, tea.Cmd) {
	// Slash/completion paths usually replace free-form text. When the line is
	// still the live composer value, expand collapsed pastes for transcript.
	if strings.TrimSpace(line) == strings.TrimSpace(m.textarea.Value()) {
		execLine, displayLine, fileAttachments := m.prepareComposerSubmission()
		return m.submitLineWithDisplayAndAttachmentsOptions(execLine, displayLine, fileAttachments, submitLineOptions{
			recordHistory: true,
		})
	}
	return m.submitLineWithDisplayAndAttachmentsOptions(strings.TrimSpace(line), m.displayLineWithAttachments(line), inputAttachmentsToSubmission(m.inputAttachments), submitLineOptions{
		recordHistory: true,
	})
}

// submitInteractiveLine is the shared keyboard/mouse entry for a complete
// composer line. It preserves the existing command availability gates and
// opens slash pickers, wizards, or dedicated overlays before falling through
// to normal submission.
func (m *Model) submitInteractiveLine(execLine string, displayLine string, attachments []Attachment) (tea.Model, tea.Cmd) {
	execLine = strings.TrimSpace(execLine)
	if isTUIExitLine(execLine) {
		m.quit = true
		return m, tea.Quit
	}
	if isSessionSelectionLine(execLine) {
		return m.submitLineWithDisplayAndAttachments(execLine, displayLine, attachments)
	}
	if execLine == "" && len(attachments) == 0 {
		return m, nil
	}
	if slashCommandName(execLine) == "experimental" {
		return m, m.openExperimental()
	}
	if slashCommandName(execLine) == "theme" {
		return m, m.submitThemeCommand(execLine)
	}
	mode := m.submissionModeForLine(execLine)
	if m.turnRunning() {
		if m.isConfiguredSlashControlLine(execLine) && !isSessionSelectionLine(execLine) && mode != SubmissionModeOverlay {
			return m, m.showHint("slash commands are unavailable while running", hintOptions{
				priority:       HintPriorityHigh,
				clearOnMessage: true,
				clearAfter:     copyHintDuration,
			})
		}
		return m.submitLineWithDisplayAndAttachmentsOptions(execLine, displayLine, attachments, submitLineOptions{
			recordHistory: true,
		})
	}
	if (execLine == "/connect" || strings.HasPrefix(execLine, "/connect ")) && m.isCommandAvailable("connect") {
		if def := m.findWizard("connect"); def != nil {
			query := strings.TrimSpace(strings.TrimPrefix(execLine, "/connect"))
			return m, m.startWizardWithQuery(def, query)
		}
		return m.submitLine("/connect")
	}
	if (execLine == "/disconnect" || strings.HasPrefix(execLine, "/disconnect ")) && m.isCommandAvailable("disconnect") {
		if def := m.findWizard("disconnect"); def != nil {
			query := strings.TrimSpace(strings.TrimPrefix(execLine, "/disconnect"))
			return m, m.startWizardWithQuery(def, query)
		}
		return m.submitLine("/disconnect")
	}
	if spec, ok := controlprompt.Lookup(slashCommandName(execLine)); ok && spec.Name == "team" && m.isCommandAvailable(spec.Name) {
		if len(strings.Fields(execLine)) != 1 {
			return m, m.showHint("usage: /team", hintOptions{priority: HintPriorityHigh, clearOnMessage: true, clearAfter: copyHintDuration})
		}
		m.resetComposerAfterOverlayOpen()
		return m, m.openSubagentOverlay()
	}
	if opened, cmd := m.tryOpenSlashArgPicker(execLine); opened {
		return m, cmd
	}
	return m.submitLineWithDisplayAndAttachmentsOptions(execLine, displayLine, attachments, submitLineOptions{
		recordHistory: true,
	})
}

func (m *Model) resetComposerAfterOverlayOpen() {
	if m == nil {
		return
	}
	m.setInputText("")
	m.clearInputOverlays()
	m.syncTextareaFromInput()
	m.historyIndex = -1
	m.historyDraft = ""
	m.historyDraftAttachments = nil
}

func (m *Model) requestRunningInterrupt() (tea.Model, tea.Cmd) {
	m.clearInputOverlays()
	var finishCmd tea.Cmd
	if m.revokeProvisionalTurnDispatch() {
		finishCmd = m.finishLiveTurn(time.Now(), true, nil)
		if m.subagentRosterRunningCount() == 0 {
			return m, tea.Batch(
				finishCmd,
				m.showHint("submission cancelled", hintOptions{
					priority:       HintPriorityHigh,
					clearOnMessage: true,
					clearAfter:     copyHintDuration,
				}),
			)
		}
	}
	m.revokeSubmissionDispatchesForTurn(m.liveTurn.generation)
	if m.cfg.CancelRunning == nil && m.cfg.cancelSession == nil {
		return m, nil
	}
	if m.runningInterruptRequested {
		return m, m.showHint("interrupt already requested", hintOptions{
			priority:       HintPriorityHigh,
			clearOnMessage: true,
			clearAfter:     copyHintDuration,
		})
	}
	cancel := m.cfg.CancelRunning
	if m.cfg.cancelSession != nil {
		sessionID, cancelSession := m.currentSessionID, m.cfg.cancelSession
		cancel = func() bool { return cancelSession(sessionID) }
	}
	generation := m.viewGeneration
	m.runningInterruptRequested = true
	m.setRunningInterruptActivity()
	return m, tea.Batch(
		finishCmd,
		m.showHint("interrupt requested", hintOptions{
			priority:       HintPriorityCritical,
			clearOnMessage: true,
			clearAfter:     systemHintDuration,
		}),
		func() tea.Msg {
			return sessionViewMessage{generation: generation, message: RunningInterruptResultMsg{Accepted: cancel()}}
		},
	)
}

func (m *Model) submitLineWithDisplay(execLine string, displayLine string) (tea.Model, tea.Cmd) {
	return m.submitLineWithDisplayAndAttachments(execLine, displayLine, inputAttachmentsToSubmission(m.inputAttachments))
}

func (m *Model) submitLineWithDisplayAndAttachments(execLine string, displayLine string, attachments []Attachment) (tea.Model, tea.Cmd) {
	return m.submitLineWithDisplayAndAttachmentsOptions(execLine, displayLine, attachments, submitLineOptions{recordHistory: true})
}

type submitLineOptions struct {
	operationID      string
	recordHistory    bool
	forceIdle        bool
	preserveComposer bool
	localID          uint64
	requestContext   context.Context
}

type resolvedSubmission struct {
	target         appserver.TurnTarget
	uiMode         SubmissionMode
	gatewayMode    SubmissionMode
	deferUntilIdle bool
}

func (m *Model) submitLineWithDisplayAndAttachmentsOptions(execLine string, displayLine string, attachments []Attachment, opts submitLineOptions) (tea.Model, tea.Cmd) {
	m.revokeUpdateOffer()
	if isTUIExitLine(execLine) {
		m.quit = true
		return m, tea.Quit
	}
	if m.sessionSwitchPending {
		return m, nil
	}
	if strings.EqualFold(strings.TrimSpace(execLine), "/resume") {
		m.clearSessionSelectionCommand(execLine)
		return m, m.openSessionPicker()
	}
	if isSessionSelectionLine(execLine) {
		return m, m.executeLineCmd(Submission{Text: execLine, DisplayText: firstNonEmpty(displayLine, execLine)})
	}
	if m.sessionObservationRecovering {
		return m, m.showHint(sessionObservationRecoveryHint, hintOptions{priority: HintPriorityHigh})
	}
	if m.sessionHistoryFailed {
		return m, m.showHint("Session history unavailable; use /resume to reconnect before sending input.", hintOptions{priority: HintPriorityHigh})
	}
	alreadyRunning := m.turnRunning()
	resolved := resolvedSubmission{
		uiMode:         SubmissionModeDefault,
		gatewayMode:    SubmissionModeDefault,
		deferUntilIdle: alreadyRunning,
	}
	if !opts.forceIdle {
		resolved = m.resolveSubmission(execLine, alreadyRunning)
	}
	mode := resolved.uiMode
	if alreadyRunning && mode != SubmissionModeOverlay && m.isConfiguredSlashControlLine(execLine) && !isSessionSelectionLine(execLine) {
		return m, m.showHint("A turn is still running. Wait for it to finish or interrupt it before sending another prompt.", hintOptions{
			priority:       HintPriorityHigh,
			clearOnMessage: true,
			clearAfter:     copyHintDuration,
		})
	}
	deferUntilIdle := resolved.deferUntilIdle
	layoutMayChange := mode == SubmissionModeOverlay
	localID := opts.localID
	if localID == 0 {
		localID = m.allocateSubmissionID()
	}
	attachments = cloneAttachments(attachments)
	var renderCmd tea.Cmd
	operationID := opts.operationID
	switch mode {
	case SubmissionModeOverlay:
		m.openBTWOverlay(execLine)
	default:
		if m.cfg.ExecuteLine != nil && m.tracksPromptOperation(execLine) {
			if operationID == "" {
				operationID = uuid.NewString()
			}
		}
		if alreadyRunning || operationID != "" {
			// Keep the typed text for presentation. Attachment markers are rebuilt
			// by the composer and must never expose the internal token characters.
			localText := displayLine
			if raw := m.textarea.Value(); opts.recordHistory && len(m.inputAttachments) == 0 && len(attachments) == 0 && strings.TrimSpace(raw) == execLine && raw != "" {
				localText = raw
			}
			if !m.pendingQueue.enqueue(pendingPromptEnqueueOptions{
				turnID:         resolved.target.TurnID,
				operationID:    operationID,
				initial:        !alreadyRunning,
				localID:        localID,
				execLine:       execLine,
				displayLine:    localText,
				attachments:    attachments,
				deferUntilIdle: deferUntilIdle,
			}) {
				return m, m.showHint("Pending input limit reached. Shorten the prompt or wait for pending input to clear.", hintOptions{
					priority: HintPriorityHigh, clearOnMessage: true, clearAfter: systemHintDuration,
				})
			}
			if opts.localID == 0 {
				renderCmd = m.commitLocalInput(m.pendingQueue[len(m.pendingQueue)-1])
			}
		}
		m.dismissWelcomeCard()
	}
	submitImages(attachments)
	m.setViewportFollowState(viewportFollowTail)

	// History stores expanded paste text + image attachments only.
	if opts.recordHistory && mode != SubmissionModeOverlay {
		m.recordHistoryEntry(strings.TrimSpace(execLine), attachmentsToInputAttachments(attachments))
		m.historyIndex = -1
		m.historyDraft = ""
		m.historyDraftAttachments = nil
	}
	submission := Submission{
		expectedTarget: resolved.target,
		OperationID:    operationID,
		Text:           strings.TrimSpace(execLine),
		DisplayText:    strings.TrimSpace(displayLine),
		Attachments:    attachments,
		Mode:           resolved.gatewayMode,
		localID:        localID,
		requestContext: opts.requestContext,
	}

	if !opts.preserveComposer {
		m.cancelClipboardPaste()
		m.textarea.SetValue("")
		m.textarea.CursorStart()
		m.input = m.input[:0]
		m.cursor = 0
		m.clearInputAttachments()
		m.adjustTextareaHeight()
		m.clearInputOverlays()
		if layoutMayChange {
			m.ensureViewportLayout()
		}
	}

	if !alreadyRunning && mode != SubmissionModeOverlay && isTUIExitLine(execLine) {
		m.syncViewportContent()
		m.quit = true
		return m, tea.Quit
	}
	if !alreadyRunning && mode != SubmissionModeOverlay {
		startedAt := time.Now()
		m.beginLiveTurn(mode, mode == SubmissionModeDefault && !m.isConfiguredSlashControlLine(execLine), startedAt)
		if echo := m.slashCommandEcho(submission.Text, submission.DisplayText); echo != "" && m.cfg.ExecuteLine != nil {
			if m.cfg.executeLineCmd != nil && slashCommandName(submission.Text) == "compact" {
				// /compact may be handled by the host or submitted to the Agent.
				submission.controlCommandEcho = echo
			} else {
				m.appendLocalSlashEcho(echo, startedAt)
			}
		}
	} else {
		m.ensureViewportLayout()
	}
	m.syncViewportContent()

	if deferUntilIdle {
		return m, renderCmd
	}
	if m.cfg.ExecuteLine == nil {
		if !alreadyRunning {
			m.stopLiveTurn()
		}
		return m, nil
	}
	cmds := []tea.Cmd{
		m.scheduleSubmissionDispatch(submission),
		m.scheduleSpinnerTick(),
		renderCmd,
	}
	return m, tea.Batch(cmds...)
}

func isTUIExitLine(line string) bool {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "/") {
		return false
	}
	spec, ok := controlprompt.Lookup(line)
	return ok && spec.Name == "quit"
}

func isSessionSelectionLine(line string) bool {
	switch slashCommandName(line) {
	case "new", "resume":
		return true
	default:
		return false
	}
}

func (m *Model) resolveSubmission(execLine string, alreadyRunning bool) resolvedSubmission {
	uiMode := m.submissionModeForLine(execLine)
	canSubmitNow := true
	if alreadyRunning && uiMode != SubmissionModeOverlay && !isSessionSelectionLine(execLine) {
		// A provisional image submission has no Turn to steer yet.
		for _, pending := range m.pendingQueue {
			if pending.initial && pending.state == pendingPromptDispatchScheduled {
				for _, item := range pending.attachments {
					if item.preparation != nil {
						return resolveSubmissionModes(uiMode, true, false)
					}
				}
			}
		}
		if service, ok := m.cfg.ControlService.(interface{ RunningPromptTarget() appserver.TurnTarget }); ok {
			target := service.RunningPromptTarget()
			resolved := resolveSubmissionModes(uiMode, alreadyRunning, target.HandleID != "" && target.RunID != "" && target.TurnID != "")
			if !resolved.deferUntilIdle {
				resolved.target = target
			}
			return resolved
		}
		canSubmitNow = m.canSubmitRunningPromptNow()
	}
	return resolveSubmissionModes(uiMode, alreadyRunning, canSubmitNow)
}

func resolveSubmissionModes(uiMode SubmissionMode, alreadyRunning bool, canSubmitNow bool) resolvedSubmission {
	if !alreadyRunning && uiMode == SubmissionModeActiveTurn {
		uiMode = SubmissionModeDefault
	}
	deferUntilIdle := alreadyRunning && uiMode != SubmissionModeOverlay && !canSubmitNow
	gatewayMode := uiMode
	if alreadyRunning && uiMode == SubmissionModeDefault && !deferUntilIdle {
		gatewayMode = SubmissionModeActiveTurn
	}
	return resolvedSubmission{
		uiMode:         uiMode,
		gatewayMode:    gatewayMode,
		deferUntilIdle: deferUntilIdle,
	}
}

func (m *Model) isTypedSessionSelectionCommand(line string) bool {
	return len(m.inputAttachments) == 0 && strings.TrimSpace(m.textarea.Value()) == strings.TrimSpace(line)
}

func (m *Model) clearSessionSelectionCommand(line string) {
	if m.isTypedSessionSelectionCommand(line) {
		m.resetComposerAfterOverlayOpen()
	}
}

func (m *Model) executeLineCmd(submission Submission) tea.Cmd {
	var loading tea.Cmd
	if isSessionSelectionLine(submission.Text) {
		if m.sessionSwitchPending {
			return nil
		}
		command, destination, _, _ := controlprompt.ParseSlash(submission.Text)
		if command != "resume" {
			destination = ""
		}
		sameSession := command == "resume" && destination == m.currentSessionID
		if !sameSession && !m.canSaveSessionDraft(destination, m.isTypedSessionSelectionCommand(submission.Text)) {
			return m.showHint("Session draft limit reached. Clear this Session’s draft before switching.", hintOptions{
				priority: HintPriorityHigh, clearOnMessage: true, clearAfter: systemHintDuration,
			})
		}
		m.clearSessionSelectionCommand(submission.Text)
		if submission.DisplayText != "" {
			m.dismissWelcomeCard()
			m.setViewportFollowState(viewportFollowTail)
			m.appendUserNarrativeBlock(NewUserNarrativeBlock(strings.TrimSpace(submission.DisplayText)))
			m.ensureViewportLayout()
			m.syncViewportContent()
		}
		m.sessionSwitchPending = true
		if m.sessionHistory != nil {
			m.sessionHistory.pendingNavigation = true
		}
		if slashCommandName(submission.Text) == "resume" {
			loading = m.showSessionHistoryLoading()
		} else {
			loading = m.scheduleSpinnerTick()
		}
	}
	submission.viewGeneration = m.viewGeneration
	sender := m.cfg.ProgramSender
	execute := func() tea.Msg {
		var msg tea.Msg
		if m.cfg.executeLineCmd != nil {
			msg = m.cfg.executeLineCmd(submission)
		} else {
			msg = m.cfg.ExecuteLine(submission)
		}
		result, ok := msg.(TaskResultMsg)
		if !ok {
			return msg
		}
		if (submission.Mode == SubmissionModeActiveTurn || submission.OperationID != "") && result.Err != nil && !result.Interrupted {
			// A failed steer does not end the main turn that was already running.
			// Preserve Control's effect certainty so only a proven no-effect
			// outcome can restore a safely retriable draft.
			result.ContinueRunning = result.ContinueRunning || submission.Mode == SubmissionModeActiveTurn
			failed := submission
			failed.Attachments = cloneAttachments(submission.Attachments)
			result.FailedSubmission = &failed
			result.SubmissionOutcome = activeSubmissionErrorOutcome(result.Err)
		}
		if isSessionSelectionLine(submission.Text) && result.Err != nil {
			result.ContinueRunning = true
		}
		result.localID = submission.localID
		result.sessionSelection = isSessionSelectionLine(submission.Text)
		generation := submission.viewGeneration
		if result.sessionSelection && sender != nil {
			_, generation = sender.sessionView()
		}
		return sessionViewMessage{generation: generation, message: result}
	}
	return tea.Batch(loading, execute)
}

func activeSubmissionErrorOutcome(err error) appserver.Outcome {
	var receiptErr *appserver.CommandReceiptError
	if errors.As(err, &receiptErr) && receiptErr.Receipt.Outcome.Valid() {
		return receiptErr.Receipt.Outcome
	}
	var outcomeErr *appserver.OutcomeError
	if errors.As(err, &outcomeErr) && outcomeErr.Outcome.Valid() {
		return outcomeErr.Outcome
	}
	// An untyped mutation or transport failure cannot prove that the request
	// was rejected before dispatch.
	return appserver.OutcomeUnknown
}

func (m *Model) allocateSubmissionID() uint64 {
	if m == nil {
		return 0
	}
	m.nextSubmissionID++
	if m.nextSubmissionID == 0 {
		m.nextSubmissionID++
	}
	return m.nextSubmissionID
}

func (m *Model) canSubmitRunningPromptNow() bool {
	if m == nil || m.cfg.CanSubmitRunningPrompt == nil {
		return true
	}
	return m.cfg.CanSubmitRunningPrompt()
}

func (m *Model) submitPendingPrompt(prompt pendingPrompt) (tea.Model, tea.Cmd) {
	return m.submitLineWithDisplayAndAttachmentsOptions(prompt.execLine, prompt.displayLine, prompt.attachments, submitLineOptions{
		localID:          prompt.localID,
		operationID:      prompt.operationID,
		preserveComposer: true,
	})
}

func (m *Model) submitPendingPromptAsIdle(prompt pendingPrompt) (tea.Model, tea.Cmd) {
	return m.submitLineWithDisplayAndAttachmentsOptions(prompt.execLine, prompt.displayLine, prompt.attachments, submitLineOptions{
		forceIdle:        true,
		preserveComposer: true,
		localID:          prompt.localID,
		operationID:      prompt.operationID,
	})
}

func (m *Model) allowsBTWSubmission() bool {
	if m == nil {
		return false
	}
	for _, one := range m.cfg.Commands {
		if strings.EqualFold(strings.TrimSpace(one), "btw") {
			return true
		}
	}
	return false
}

func (m *Model) tryToggleFoldToken(blockID string, token string) bool {
	if token == userMessageFoldToken {
		block, ok := m.doc.Find(blockID).(*UserNarrativeBlock)
		if !ok {
			return false
		}
		block.expanded = !block.expanded
		m.markViewportBlockDirty(blockID)
		return true
	}
	if key, ok := strings.CutPrefix(strings.TrimSpace(token), "acp_reasoning:"); ok {
		return m.tryToggleACPReasoningToken(blockID, key)
	}
	if key, ok := strings.CutPrefix(strings.TrimSpace(token), "acp_exploration_stage:"); ok {
		return m.tryToggleACPExplorationStageToken(blockID, key)
	}
	if key, ok := strings.CutPrefix(strings.TrimSpace(token), "acp_exploration_stable:"); ok {
		return m.tryToggleACPExplorationStageToken(blockID, key)
	}
	if key, ok := strings.CutPrefix(strings.TrimSpace(token), agentMessageFoldTokenPrefix); ok {
		return m.tryToggleACPAgentMessageToken(blockID, key)
	}
	if callID, ok := strings.CutPrefix(strings.TrimSpace(token), subagentOutputOverlayTokenPrefix); ok {
		return m.openSubagentOutputOverlay(blockID, callID)
	}
	if callID, ok := strings.CutPrefix(strings.TrimSpace(token), agentMessageTargetOverlayTokenPrefix); ok {
		return m.openSubagentOutputOverlayForMessage(blockID, callID)
	}
	callID, ok := strings.CutPrefix(strings.TrimSpace(token), "acp_tool_panel:")
	if !ok || strings.TrimSpace(callID) == "" {
		return false
	}
	switch blk := m.doc.Find(strings.TrimSpace(blockID)).(type) {
	case *ParticipantTurnBlock:
		handle := taskStreamPanelHandle(blk.Events, callID)
		if !blk.toggleToolPanelClick(callID) {
			return false
		}
		if handle != "" {
			m.reconcileTaskStreamOwner(callID, handle)
		}
		return true
	case *MainACPTurnBlock:
		handle := taskStreamPanelHandle(blk.Events, callID)
		if !blk.toggleToolPanelClick(callID) {
			return false
		}
		if handle != "" {
			m.reconcileTaskStreamOwner(callID, handle)
		}
		return true
	default:
		return false
	}
}

func (m *Model) tryToggleACPAgentMessageToken(blockID string, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	switch blk := m.doc.Find(strings.TrimSpace(blockID)).(type) {
	case *ParticipantTurnBlock:
		return blk.toggleAgentMessageExpanded(key)
	case *MainACPTurnBlock:
		return blk.toggleAgentMessageExpanded(key)
	default:
		return false
	}
}

func (m *Model) tryToggleACPReasoningToken(blockID string, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	switch blk := m.doc.Find(strings.TrimSpace(blockID)).(type) {
	case *ParticipantTurnBlock:
		return blk.toggleReasoningExpanded(key)
	case *MainACPTurnBlock:
		return blk.toggleReasoningExpanded(key)
	default:
		return false
	}
}

func (m *Model) tryToggleACPExplorationStageToken(blockID string, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	switch blk := m.doc.Find(strings.TrimSpace(blockID)).(type) {
	case *ParticipantTurnBlock:
		return blk.toggleExplorationExpanded(key)
	case *MainACPTurnBlock:
		return blk.toggleExplorationExpanded(key)
	default:
		return false
	}
}

func (m *Model) submissionModeForLine(line string) SubmissionMode {
	trimmed := strings.TrimSpace(line)
	if m.allowsBTWSubmission() && (trimmed == "/btw" || strings.HasPrefix(trimmed, "/btw ")) {
		return SubmissionModeOverlay
	}
	return SubmissionModeDefault
}

func (m *Model) openBTWOverlay(line string) {
	if m == nil {
		return
	}
	question := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "/btw"))
	m.btwDismissed = false
	m.btwOverlay = &btwOverlayState{
		Question: question,
		Loading:  true,
		Scroll:   0,
	}
}

func (m *Model) handleBTWOverlayKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m == nil || m.btwOverlay == nil {
		return m, nil
	}
	switch {
	case key.Matches(msg, m.keys.Back):
		m.revokeOverlaySubmissionDispatches()
		m.dropPendingStreamSmoothing(streamSmoothingKey("btw", "", "answer", ""))
		m.btwOverlay = nil
		m.btwDismissed = true
		m.ensureViewportLayout()
		return m, nil
	case key.Matches(msg, m.keys.HistoryPrev):
		m.scrollBTW(-1)
		return m, nil
	case key.Matches(msg, m.keys.HistoryNext):
		m.scrollBTW(1)
		return m, nil
	case key.Matches(msg, m.keys.PageUp):
		m.scrollBTW(-m.btwVisibleBudget())
		return m, nil
	case key.Matches(msg, m.keys.PageDown):
		m.scrollBTW(m.btwVisibleBudget())
		return m, nil
	default:
		return m, nil
	}
}
