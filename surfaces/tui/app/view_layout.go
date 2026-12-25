package tuiapp

import (
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/x/ansi"
)

// ---------------------------------------------------------------------------
// Layout helpers
// ---------------------------------------------------------------------------

// computeLayout returns (viewportHeight, bottomHeight).
func (m *Model) computeLayout() (int, int) {
	bottomHeight := m.bottomSectionHeight()
	vpHeight := maxInt(1, m.workspaceLayout().main.height-bottomHeight)
	return vpHeight, bottomHeight
}

// bottomSectionHeight calculates how many lines the fixed bottom area needs.
func (m *Model) bottomSectionHeight() int {
	return m.preComposerFixedHeight() + m.promptModalReservedHeight() + m.composerSectionHeight()
}

// composerSectionHeight counts from the top of the composer through the status bar.
func (m *Model) composerSectionHeight() int {
	lines := 0
	// Composer top padding before input.
	lines += tuikit.ComposerPadTop

	// Input bar (with minimum height) plus optional ComposerBg container padding.
	inputH := maxInt(tuikit.ComposerMinHeight, m.textarea.Height())
	lines += inputH
	lines += m.composerChrome().verticalRows()

	// Composer bottom padding.
	lines += tuikit.ComposerPadBottom

	// Status footer.
	lines += 1

	// Status bar bottom padding.
	lines += tuikit.StatusBarPadBottom

	return lines
}

func (m *Model) promptModalReservedHeight() int {
	if m == nil || m.activePrompt == nil || m.width <= 0 || m.height <= 0 {
		return 0
	}
	if m.themePicker != nil && m.activePrompt == m.themePicker.prompt {
		return 0 // The centered theme picker overlays, rather than displaces, content.
	}
	modal := ansi.Strip(m.renderPromptModal())
	if strings.TrimSpace(modal) == "" {
		return 0
	}
	return strings.Count(modal, "\n") + 1
}

// syncViewportContent rebuilds the viewport content from the document model
// plus any in-progress streaming content, then sets it on the viewport.
// Both styled and plain text are wrapped independently from RenderedRow,
// making RenderedRow the single layout truth.
func (m *Model) syncViewportContent() {
	if m.viewportSyncDepth > 0 || m.sessionPicker != nil {
		m.viewportDirty = true
		return
	}
	anchor := m.viewportAnchorAt(m.viewportVisibleOffset())
	selectionStart := m.viewportAnchorAt(m.selectionStart.line)
	selectionEnd := m.viewportAnchorAt(m.selectionEnd.line)
	selected := m.selecting || m.hasSelectionRange()
	m.viewportSyncPending = false
	m.offscreenViewportDirty = false
	m.offscreenViewportTickScheduled = false
	m.offscreenViewportSyncAt = time.Time{}
	wrapWidth := maxInt(1, m.viewport.Width())
	ctx := m.blockRenderContext(wrapWidth)
	if m.lastViewportRenderHeight != 0 && m.lastViewportRenderHeight != ctx.Height {
		m.markCompactHeightBudgetBlocksDirty()
	}
	contextKey := viewportRenderContextKey(ctx)
	deferSetContent := m.dirtyViewportBlocksCanDeferSetContent()
	incremental := false
	if len(m.dirtyViewportBlocks) == 0 &&
		!m.viewportStructureDirty &&
		m.lastViewportRenderContextKey == contextKey &&
		m.viewportRenderCacheMatchesDocument(ctx) {
		if m.streamLine == m.lastViewportStreamLine {
			if m.isViewportFollowTail() && !m.viewportContentStale {
				m.viewport.GotoBottom()
			}
			m.materializeVisibleViewport()
			return
		}
		m.rebuildViewportLineCaches(ctx)
		incremental = true
	} else {
		incremental = m.syncDirtyViewportRenderEntries(ctx)
	}
	if !incremental {
		m.rebuildViewportRenderCache(ctx)
		m.materializeViewportEntries(ctx, anchor)
		m.rebuildViewportLineCaches(ctx)
		m.viewportStructureDirty = false
		m.diag.ViewportFullSyncs++
	} else {
		m.diag.ViewportIncrementalSyncs++
	}
	syncReason := "incremental_sync"
	if !incremental {
		syncReason = "full_sync"
	}
	m.lastViewportRenderContextKey = contextKey
	m.lastViewportRenderHeight = ctx.Height
	clear(m.dirtyViewportBlocks)
	m.viewportContentVersion++
	m.lastViewportStreamLine = m.streamLine

	m.renderViewportContent(syncReason, deferSetContent)
	if !m.isViewportFollowTail() {
		m.viewport.SetYOffset(m.viewportAnchorLine(anchor, m.viewport.YOffset()))
	}
	if selected {
		m.selectionStart.line = m.viewportAnchorLine(selectionStart, m.selectionStart.line)
		m.selectionEnd.line = m.viewportAnchorLine(selectionEnd, m.selectionEnd.line)
		m.bumpViewportSelectionVersion()
	}
	if incremental {
		m.materializeVisibleViewport()
	}
}

func (m *Model) markPulseDirtyViewportBlocks() bool {
	if m == nil || m.doc == nil || len(m.viewportRenderEntries) == 0 {
		return false
	}
	marked := false
	for i := range m.viewportRenderEntries {
		entry := &m.viewportRenderEntries[i]
		if !entry.materialized {
			continue
		}
		switch block := m.doc.Find(entry.blockID).(type) {
		case *MainACPTurnBlock:
			if acpTranscriptEventsHaveRunningTool(block.Events) {
				m.markViewportBlockDirty(entry.blockID)
				marked = true
			}
		case *ParticipantTurnBlock:
			if acpTranscriptEventsHaveRunningTool(block.Events) {
				m.markViewportBlockDirty(entry.blockID)
				marked = true
			}
		}
	}
	return marked
}

func (m *Model) dirtyViewportBlocksOnlyActiveNarrative() bool {
	if m == nil || len(m.dirtyViewportBlocks) == 0 || m.viewportStructureDirty {
		return false
	}
	if m.streamLine != m.lastViewportStreamLine {
		return false
	}
	for blockID := range m.dirtyViewportBlocks {
		switch block := m.doc.Find(blockID).(type) {
		case *MainACPTurnBlock:
			if !narrativeEventsHaveActiveTail(block.Events, block.Status) {
				return false
			}
		case *ParticipantTurnBlock:
			if !narrativeEventsHaveActiveTail(block.Events, block.Status) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (m *Model) dirtyViewportBlocksCanDeferSetContent() bool {
	if m == nil || len(m.dirtyViewportBlocks) == 0 || m.viewportStructureDirty {
		return false
	}
	if m.streamLine != m.lastViewportStreamLine || m.viewport.XOffset() != 0 {
		return false
	}
	for blockID := range m.dirtyViewportBlocks {
		switch block := m.doc.Find(blockID).(type) {
		case *MainACPTurnBlock:
			if !activeTurnBlockCanDeferSetContent(block.Events, block.Status) {
				return false
			}
		case *ParticipantTurnBlock:
			if !activeTurnBlockCanDeferSetContent(block.Events, block.Status) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func activeTurnBlockCanDeferSetContent(events []SubagentEvent, status string) bool {
	if isTerminalACPTranscriptStatus(status) {
		return false
	}
	return narrativeEventsHaveActiveTail(events, status) || acpTranscriptEventsHaveRunningTool(events)
}

func narrativeEventsHaveActiveTail(events []SubagentEvent, status string) bool {
	if isTerminalACPTranscriptStatus(status) {
		return false
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if !activeNarrativeEventKind(event.Kind) {
			continue
		}
		return event.ActiveBuffer != nil && event.ActiveBuffer.HasTail()
	}
	return false
}

func (m *Model) beginDeferredViewportSync() {
	if m == nil {
		return
	}
	m.viewportSyncDepth++
}

func (m *Model) endDeferredViewportSync() {
	if m == nil || m.viewportSyncDepth == 0 {
		return
	}
	m.viewportSyncDepth--
	if m.viewportSyncDepth == 0 && m.viewportDirty {
		m.viewportDirty = false
		m.syncViewportContent()
	}
}

func normalizeWrappedPlainSegments(segments []string) []string {
	if len(segments) == 0 {
		return nil
	}
	out := make([]string, len(segments))
	for i, seg := range segments {
		out[i] = strings.TrimRight(seg, " ")
	}
	return out
}

func (m *Model) adaptHistoryLineForViewport(line string, wrapWidth int) string {
	plain := strings.TrimSpace(ansi.Strip(line))
	prefix := ""
	switch {
	case strings.HasPrefix(plain, "▸ SPAWN "):
		prefix = "▸ SPAWN "
	default:
		return line
	}
	taskText := strings.TrimSpace(strings.TrimPrefix(plain, prefix))
	if taskText == "" {
		return line
	}
	style := tuikit.LineStyleTool
	gutter := tuikit.LineExtraGutter(style)
	available := max(wrapWidth-displayColumns(gutter)-displayColumns(prefix), 16)
	targetWidth := minInt(available, maxInt(24, wrapWidth*2/3))
	adapted := prefix + truncateMiddleDisplay(taskText, targetWidth)
	colored := tuikit.ColorizeLogLine(adapted, style, m.theme)
	return gutter + colored
}

// deriveViewportPlainLines strips ANSI from styled lines to produce plain text.
// This is the rendered-text-first approach: what the user sees on screen
// (minus colors) is what they get when copying.
func deriveViewportPlainLines(buf []string, styledLines []string) []string {
	if cap(buf) < len(styledLines) {
		buf = make([]string, 0, len(styledLines))
	}
	for _, sl := range styledLines {
		buf = append(buf, strings.TrimRight(ansi.Strip(sl), " "))
	}
	return buf
}

func viewportLinesFingerprint(lines []string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strconv.Itoa(len(lines))))
	_, _ = h.Write([]byte{0})
	for _, line := range lines {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{0})
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

func truncateMiddleDisplay(text string, width int) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if text == "" || width <= 0 || displayColumns(text) <= width {
		return text
	}
	ellipsis := "......"
	ellipsisWidth := displayColumns(ellipsis)
	if width <= ellipsisWidth {
		return sliceByDisplayColumns(text, 0, width)
	}
	head := (width - ellipsisWidth) * 2 / 3
	tail := (width - ellipsisWidth) - head
	if head <= 0 {
		head = 1
	}
	if tail <= 0 {
		tail = 1
	}
	total := displayColumns(text)
	prefix := sliceByDisplayColumns(text, 0, head)
	suffix := sliceByDisplayColumns(text, total-tail, total)
	return prefix + ellipsis + suffix
}

func (m *Model) hasUnmaterializedViewportEntries() bool {
	if m == nil {
		return false
	}
	for i := range m.viewportRenderEntries {
		if !m.viewportRenderEntries[i].materialized && m.viewportRenderEntries[i].lineCount > 0 {
			return true
		}
	}
	return false
}

// syncViewportPlaceholderLength keeps Bubbles' scroll bounds aligned with
// m.viewportStyledLines without copying or ANSI-measuring full-history rows.
// Visible rows are rendered directly from m.viewportStyledLines[offset:end].
func (m *Model) syncViewportPlaceholderLength(targetLen int, reason string) {
	if m == nil || targetLen < 2 {
		return
	}
	if m.viewportUsingPlaceholders && m.viewport.TotalLineCount() == targetLen {
		m.viewportContentStale = false
		m.lastViewportViewKey = ""
		return
	}
	if len(m.viewportPlaceholderLines) < targetLen {
		m.viewportPlaceholderLines = make([]string, targetLen)
	}
	placeholders := m.viewportPlaceholderLines[:targetLen]
	m.observeViewportSetContent(placeholders, reason)
	m.viewport.SetContentLines(placeholders)
	m.viewportUsingPlaceholders = true
	m.viewportContentStale = false
	m.lastViewportContent = ""
	m.lastViewportViewKey = ""
}

func (m *Model) renderViewportContent(reason string, activeTailOnly bool) {
	start := time.Now()
	lines := m.viewportStyledLines
	if m.lastViewportContentVersion != m.viewportContentVersion {
		if activeTailOnly && m.isViewportFollowTail() && m.viewport.XOffset() == 0 {
			m.viewportContentStale = true
			m.lastViewportViewKey = ""
		} else if m.hasUnmaterializedViewportEntries() && m.viewport.XOffset() == 0 && len(lines) >= 2 {
			m.syncViewportPlaceholderLength(len(lines), reason)
		} else {
			fingerprint := viewportLinesFingerprint(lines)
			if m.viewportUsingPlaceholders || fingerprint != m.lastViewportContent {
				m.observeViewportSetContent(lines, reason)
				m.viewport.SetContentLines(append([]string(nil), lines...))
				m.lastViewportContent = fingerprint
				m.viewportUsingPlaceholders = false
				m.viewportContentStale = false
				m.lastViewportViewKey = ""
			}
		}
		m.lastViewportContentVersion = m.viewportContentVersion
	}

	// Auto-scroll: decide based on current state AFTER SetContent so
	// that scroll decisions use the up-to-date content length. The
	// previous approach sampled AtBottom() before SetContent, which
	// could produce the wrong decision when content/height changed.
	if m.isViewportFollowTail() {
		if !m.viewportContentStale {
			m.viewport.GotoBottom()
		}
	}
	m.streamPlayback.LastFrameRenderCost = time.Since(start)
}

func (m *Model) materializeViewportContentIfStale() {
	if m == nil || !m.viewportContentStale {
		return
	}
	offset := m.viewportVisibleOffset()
	if m.hasUnmaterializedViewportEntries() && m.viewport.XOffset() == 0 && len(m.viewportStyledLines) >= 2 {
		m.syncViewportPlaceholderLength(len(m.viewportStyledLines), "stale_materialize")
		if maxOffset := m.viewportMaxOffset(); offset > maxOffset {
			offset = maxOffset
		}
		m.viewport.SetYOffset(offset)
		return
	}
	lines := append([]string(nil), m.viewportStyledLines...)
	m.observeViewportSetContent(lines, "stale_materialize")
	m.viewport.SetContentLines(lines)
	if maxOffset := m.viewportMaxOffset(); offset > maxOffset {
		offset = maxOffset
	}
	m.viewport.SetYOffset(offset)
	m.lastViewportContent = viewportLinesFingerprint(lines)
	m.viewportUsingPlaceholders = false
	m.viewportContentStale = false
	m.lastViewportViewKey = ""
}

func (m *Model) offscreenViewportSyncInterval() time.Duration {
	interval := m.streamTickInterval() * 5
	if interval < offscreenViewportSyncIntervalFloor {
		interval = offscreenViewportSyncIntervalFloor
	}
	if interval > offscreenViewportSyncIntervalMax {
		interval = offscreenViewportSyncIntervalMax
	}
	return interval
}

func (m *Model) shouldDeferStreamViewportSync() bool {
	if m == nil {
		return false
	}
	if m.selecting || m.inputSelecting || m.fixedSelecting {
		return true
	}
	if m.hasSelectionRange() {
		return true
	}
	return !m.isViewportFollowTail()
}

func (m *Model) ensureViewportSyncTick() tea.Cmd {
	if m == nil || !m.viewportSyncPending || m.viewportSyncTickScheduled {
		return nil
	}
	m.viewportSyncTickScheduled = true
	m.diag.ViewportQueuedSyncs++
	return frameTickCmd(frameTickViewportSync, m.streamTickInterval())
}

func (m *Model) ensureOffscreenViewportTick() tea.Cmd {
	if m == nil || !m.offscreenViewportDirty || m.offscreenViewportTickScheduled {
		return nil
	}
	delay := time.Until(m.offscreenViewportSyncAt)
	if delay <= 0 {
		delay = time.Millisecond
	}
	m.offscreenViewportTickScheduled = true
	return frameTickCmd(frameTickOffscreen, delay)
}

func (m *Model) requestStreamViewportSync() tea.Cmd {
	if m == nil {
		return nil
	}
	if m.sessionPicker != nil {
		m.viewportDirty = true
		return nil
	}
	if !m.shouldDeferStreamViewportSync() {
		m.viewportSyncPending = true
		return m.ensureViewportSyncTick()
	}
	m.offscreenViewportDirty = true
	if m.offscreenViewportSyncAt.IsZero() {
		m.offscreenViewportSyncAt = time.Now().Add(m.offscreenViewportSyncInterval())
	}
	return m.ensureOffscreenViewportTick()
}

func (m *Model) flushPendingViewportSync() tea.Cmd {
	if m == nil || !m.viewportSyncPending {
		return nil
	}
	m.viewportSyncPending = false
	if m.shouldDeferStreamViewportSync() {
		m.offscreenViewportDirty = true
		if m.offscreenViewportSyncAt.IsZero() {
			m.offscreenViewportSyncAt = time.Now().Add(m.offscreenViewportSyncInterval())
		}
		return m.ensureOffscreenViewportTick()
	}
	m.syncViewportContent()
	return nil
}

func (m *Model) flushPendingOffscreenViewportSync(now time.Time) tea.Cmd {
	if m == nil || !m.offscreenViewportDirty {
		m.offscreenViewportSyncAt = time.Time{}
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	if m.shouldDeferStreamViewportSync() {
		m.offscreenViewportSyncAt = now.Add(m.offscreenViewportSyncInterval())
		m.diag.ViewportSkippedSyncs++
		return m.ensureOffscreenViewportTick()
	}
	m.syncViewportContent()
	return nil
}

// ensureViewportLayout reconciles the viewport height with the current
// bottom-section layout. Call this from Update() after any state change
// that may affect bottomSectionHeight, such as resizing the textarea
// or changing the plan. Moving this out of View() avoids
// mutating viewport state during rendering, which can cause the scroll
// offset and visible content to desynchronize for one or more frames —
// producing the "invisible but selectable text" artefact.
func (m *Model) ensureViewportLayout() {
	vpHeight, _ := m.computeLayout()
	if m.viewport.Height() != vpHeight {
		m.viewport.SetHeight(vpHeight)
		m.syncViewportContent()
	}
}

func (m *Model) clearSelection() {
	changed := m.selecting || m.selectionStart.line >= 0 || m.selectionEnd.line >= 0
	m.selecting = false
	m.cancelSelectionAutoScroll()
	m.selectionStart = textSelectionPoint{line: -1, col: -1}
	m.selectionEnd = textSelectionPoint{line: -1, col: -1}
	if m.viewportFollowState == viewportSelecting {
		m.leaveViewportSelecting()
	}
	if changed {
		m.bumpViewportSelectionVersion()
	}
}

func (m *Model) bumpViewportSelectionVersion() {
	if m == nil {
		return
	}
	m.viewportSelectionVersion++
	m.lastViewportViewKey = ""
}

func (m *Model) markViewportBlockDirty(blockID string) {
	blockID = strings.TrimSpace(blockID)
	if m == nil || blockID == "" {
		return
	}
	if m.dirtyViewportBlocks == nil {
		m.dirtyViewportBlocks = make(map[string]struct{})
	}
	m.dirtyViewportBlocks[blockID] = struct{}{}
}

func (m *Model) markCompactHeightBudgetBlocksDirty() {
	if m == nil || m.doc == nil {
		return
	}
	for _, block := range m.doc.Blocks() {
		switch b := block.(type) {
		case *WelcomeBlock:
			m.markViewportBlockDirty(b.BlockID())
		case *MainACPTurnBlock:
			if b.compactHeightBudget.heightSensitive() || hasHeightSensitiveLiveReasoning(b.Events, b.Status) {
				m.markViewportBlockDirty(b.BlockID())
			}
		case *ParticipantTurnBlock:
			if b.compactHeightBudget.heightSensitive() || hasHeightSensitiveLiveReasoning(b.Events, b.Status) {
				m.markViewportBlockDirty(b.BlockID())
			}
		}
	}
}

func (m *Model) markViewportStructureDirty() {
	if m == nil {
		return
	}
	m.viewportStructureDirty = true
}

func (m *Model) clearInputSelection() {
	m.inputSelecting = false
	m.inputSelectionStart = textSelectionPoint{line: -1, col: -1}
	m.inputSelectionEnd = textSelectionPoint{line: -1, col: -1}
}

func (m *Model) clearFixedSelection() {
	m.fixedSelecting = false
	m.fixedSelectionArea = fixedSelectionNone
	m.fixedSelectionStart = textSelectionPoint{line: -1, col: -1}
	m.fixedSelectionEnd = textSelectionPoint{line: -1, col: -1}
}

func (m *Model) hasSelectionRange() bool {
	start, end, ok := normalizedSelectionRange(m.selectionStart, m.selectionEnd, len(m.viewportPlainLines))
	if !ok {
		return false
	}
	return start.line != end.line || start.col != end.col
}

func (m *Model) mousePointToContentPoint(x int, y int, clamp bool) (textSelectionPoint, bool) {
	y = m.screenYToFrameY(y)
	if len(m.viewportPlainLines) == 0 || m.viewport.Height() <= 0 {
		return textSelectionPoint{}, false
	}
	if !clamp {
		columnStart := m.mainColumnX()
		columnEnd := columnStart + m.mainColumnWidth()
		if x < columnStart || x >= columnEnd {
			return textSelectionPoint{}, false
		}
	}
	vy := y
	if clamp {
		if vy < 0 {
			vy = 0
		}
		if vy >= m.viewport.Height() {
			vy = m.viewport.Height() - 1
		}
	} else if vy < 0 || vy >= m.viewport.Height() {
		return textSelectionPoint{}, false
	}

	line := max(m.viewportVisibleOffset()+vy, 0)
	if line >= len(m.viewportPlainLines) {
		line = len(m.viewportPlainLines) - 1
	}

	col := max(x-m.mainColumnX()-tuikit.GutterNarrative, 0)
	width := displayColumns(m.viewportPlainLines[line])
	if line < len(m.viewportClickBounds) {
		width = maxInt(width, m.viewportClickBounds[line].end)
	}
	if col > width {
		col = width
	}
	indent := selectionIndentAt(m.viewportSelectionIndents, line, width)
	content := sliceByDisplayColumns(m.viewportPlainLines[line], indent, width)
	contentCol := alignDisplayColumnToCharBoundary(content, maxInt(0, col-indent))
	col = indent + contentCol
	return textSelectionPoint{line: line, col: col}, true
}

func (m *Model) inputAreaBounds() (startY int, height int, ok bool) {
	y := m.viewport.Height()
	y += m.preComposerFixedHeight()
	// composer top padding
	y += tuikit.ComposerPadTop
	y += m.composerChrome().topRows()
	h := maxInt(tuikit.ComposerMinHeight, m.textarea.Height())
	return y, h, true
}

func (m *Model) mousePointToInputPoint(x int, y int, clamp bool, lines []string) (textSelectionPoint, bool) {
	y = m.screenYToFrameY(y)
	startY, height, ok := m.inputAreaBounds()
	if !ok || len(lines) == 0 {
		return textSelectionPoint{}, false
	}
	ry := y - startY
	if clamp {
		if ry < 0 {
			ry = 0
		}
		if ry >= height {
			ry = height - 1
		}
	} else if ry < 0 || ry >= height {
		return textSelectionPoint{}, false
	}
	if ry >= len(lines) {
		ry = len(lines) - 1
	}
	col := x - m.mainColumnX() - m.composerInputColumnOffset()
	if col < 0 {
		col = 0
	}
	width := displayColumns(lines[ry])
	if col > width {
		col = width
	}
	return textSelectionPoint{line: ry, col: col}, true
}

func (m *Model) selectionText() string {
	start, end, ok := normalizedSelectionRange(m.selectionStart, m.selectionEnd, len(m.viewportPlainLines))
	if !ok {
		return ""
	}
	return selectionTextFromLinesWithIndents(m.viewportPlainLines, m.viewportSelectionIndents, start, end)
}

type fixedTextRegion struct {
	area fixedSelectionArea
	y    int
	text string
}

func (m *Model) fixedTextRegions() []fixedTextRegion {
	layout := m.fixedRowLayout()
	return []fixedTextRegion{
		{area: fixedSelectionHint, y: layout.hintY, text: m.hintRowText()},
		{area: fixedSelectionFooter, y: layout.footerY, text: m.footerRowText()},
	}
}

type fixedRowLayout struct {
	hintY   int
	footerY int
}

func (m *Model) fixedRowLayout() fixedRowLayout {
	y := m.viewport.Height()
	layout := fixedRowLayout{
		hintY: y + 1 + m.primaryDrawerOffsetHeight(),
	}
	y += m.preComposerFixedHeight()
	y += tuikit.ComposerPadTop
	y += m.composerChrome().verticalRows()
	y += maxInt(tuikit.ComposerMinHeight, m.textarea.Height())
	y += tuikit.ComposerPadBottom // composer bottom padding
	layout.footerY = y
	return layout
}

func (m *Model) preComposerFixedHeight() int {
	return 3 + m.primaryDrawerOffsetHeight()
}

func (m *Model) primaryDrawerOffsetHeight() int {
	height := m.primaryDrawerHeight()
	if height <= 0 {
		return 0
	}
	return height + 1
}

func (m *Model) fixedRegionAt(y int) (fixedTextRegion, bool) {
	y = m.screenYToFrameY(y)
	for _, region := range m.fixedTextRegions() {
		if region.y == y {
			return region, true
		}
	}
	return fixedTextRegion{}, false
}

func (m *Model) screenYToFrameY(y int) int {
	if y < 0 {
		return y
	}
	return y - m.workspaceLayout().main.y + maxInt(0, m.frameTopTrim)
}

func (m *Model) fixedRowPoint(region fixedTextRegion, x int, clamp bool) (textSelectionPoint, bool) {
	contentWidth := m.fixedRowContentWidth()
	col := x - m.mainColumnX() - tuikit.StatusInset // account for status-row horizontal padding
	if clamp {
		if col < 0 {
			col = 0
		}
		if col > contentWidth {
			col = contentWidth
		}
	} else if col < 0 || col > contentWidth {
		return textSelectionPoint{}, false
	}
	lineWidth := displayColumns(region.text)
	if col > lineWidth {
		col = lineWidth
	}
	return textSelectionPoint{line: 0, col: col}, true
}

func (m *Model) fixedSelectionText() string {
	if m.fixedSelectionArea == fixedSelectionNone {
		return ""
	}
	start, end, ok := normalizedSelectionRange(m.fixedSelectionStart, m.fixedSelectionEnd, 1)
	if !ok {
		return ""
	}
	for _, region := range m.fixedTextRegions() {
		if region.area == m.fixedSelectionArea {
			return selectionTextFromLines([]string{region.text}, start, end)
		}
	}
	return ""
}

func (m *Model) renderFixedRow(area fixedSelectionArea, plain string, rendered string, style lipgloss.Style) string {
	line := plain
	if m.fixedSelectionArea == area {
		start, end, ok := normalizedSelectionRange(m.fixedSelectionStart, m.fixedSelectionEnd, 1)
		if ok && (start.line != end.line || start.col != end.col) {
			line = renderSelectionOnLines([]string{plain}, start, end, m.theme.SelectionStyle())[0]
			return style.Render(line)
		}
	}
	if rendered == "" {
		rendered = line
	}
	return style.Render(rendered)
}

// indentBlock adds a fixed left margin to every line of a multi-line block.
func indentBlock(block string, indent int) string {
	if indent <= 0 || block == "" {
		return block
	}
	pad := strings.Repeat(" ", indent)
	lines := strings.Split(block, "\n")
	for i := range lines {
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n")
}
