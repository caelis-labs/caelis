package tuiapp

import tea "charm.land/bubbletea/v2"

type completionKind uint8

const (
	completionNone completionKind = iota
	completionMention
	completionSlashArg
	completionSlashCommand
)

type completionWindowState struct {
	kind  completionKind
	start int
}

type completionOverlayChrome struct {
	useBorder        bool
	topBorderRows    int
	bottomBorderRows int
	topInsetRows     int
	bottomInsetRows  int
	footerRows       int
	headerRows       int
	detailRows       int
}

func completionOverlayChromeFor(useBorder bool) completionOverlayChrome {
	chrome := completionOverlayChrome{useBorder: useBorder, footerRows: 1}
	if useBorder {
		chrome.topBorderRows = 1
		chrome.bottomBorderRows = 1
		chrome.topInsetRows = 1
		chrome.bottomInsetRows = 1
	}
	return chrome
}

func (c completionOverlayChrome) rowCount() int {
	return c.topBorderRows +
		c.bottomBorderRows +
		c.topInsetRows +
		c.bottomInsetRows +
		c.footerRows + c.headerRows + c.detailRows
}

func (c completionOverlayChrome) candidateOffset() int {
	return c.topBorderRows + c.topInsetRows + c.headerRows
}

func (m *Model) slashMenuOpen() bool {
	return m.subagentOverlay == nil && !m.slashSkillOnly && m.activeCompletionKind() == completionSlashCommand
}

// The slash menu occupies the spacer and hidden hint rows above the composer.
// Keep the same reservation for window sizing, painting and pointer hits.
func (m *Model) completionBottomHeight() int {
	if m.slashMenuOpen() {
		return m.composerSectionHeight()
	}
	return m.bottomSectionHeight()
}

func (m *Model) completionChrome() completionOverlayChrome {
	if m.slashMenuOpen() {
		return completionOverlayChrome{bottomInsetRows: 1}
	}
	if m.isModelPicker() {
		return m.modelPickerChrome()
	}
	return completionOverlayChromeFor(m.overlayUsesBorder())
}

func (m *Model) modelPickerChrome() completionOverlayChrome {
	chrome := completionOverlayChrome{useBorder: m.overlayUsesBorder(), footerRows: 1}
	if chrome.useBorder {
		chrome.topBorderRows = 1
		chrome.bottomBorderRows = 1
	}
	chrome.headerRows = 2
	if m.height > 0 && m.height < 14 {
		chrome.headerRows = 1
	}
	if m.isModelPicker() && !m.isModelPickerSpeedStep() {
		if m.slashArgRequestPending || (m.modelPicker != nil && m.modelPicker.loadFailed) || len(m.visibleSlashArgCandidates()) == 0 {
			chrome.detailRows = 2
			if m.height > 0 && m.height < 20 {
				chrome.detailRows = 1
			}
		}
	}
	return chrome
}

// completionOverlayGeometry is the single paint and pointer layout model for
// the active completion overlay.
type completionOverlayGeometry struct {
	kind           completionKind
	selected       int
	windowStart    int
	windowEnd      int
	total          int
	left           int
	top            int
	width          int
	height         int
	innerWidth     int
	candidateTop   int
	candidateCount int
	chrome         completionOverlayChrome
	scroll         completionScrollAffordance
}

func (m *Model) completionOverlayBodyLimit() int {
	limit := completionOverlayVisibleItems
	if m.isModelPicker() {
		limit = pickerDrawerVisibleItems
	}
	return m.completionOverlayBodyLimitFor(m.completionChrome(), limit)
}

func (m *Model) completionOverlayBodyLimitFor(chrome completionOverlayChrome, limit int) int {
	if m.height > 0 {
		available := m.workspaceLayout().main.height - m.completionBottomHeight() - chrome.rowCount()
		limit = min(limit, max(1, available))
	}
	return limit
}

func (m *Model) buildCompletionOverlayGeometry(snapshot completionSnapshot) completionOverlayGeometry {
	total := maxInt(0, snapshot.total)
	selected := snapshot.selected
	if selected < 0 {
		selected = 0
	}
	if selected >= total && total > 0 {
		selected = total - 1
	}
	bodyLimit := m.completionOverlayBodyLimit()
	visible := minInt(total, bodyLimit)
	start := 0
	if m.completionWindow.kind == snapshot.kind {
		start = m.completionWindow.start
	} else {
		start, _ = completionWindowRange(selected, total, visible)
	}
	maxStart := maxInt(0, total-visible)
	if start < 0 {
		start = 0
	}
	if start > maxStart {
		start = maxStart
	}
	if selected < start {
		start = selected
	}
	if selected >= start+visible && visible > 0 {
		start = selected - visible + 1
	}
	if start < 0 {
		start = 0
	}
	if start > maxStart {
		start = maxStart
	}
	end := minInt(total, start+visible)
	bodyRows := end - start
	geometry := m.completionOverlayFrameGeometry(m.completionChrome(), bodyRows)
	atBottom := selected >= total-1
	geometry.kind = snapshot.kind
	geometry.selected = selected
	geometry.windowStart, geometry.windowEnd = start, end
	geometry.total = total
	geometry.candidateCount = end - start
	geometry.scroll = completionScrollFromWindow(start, end, total, atBottom, snapshot.canLoadMore)
	return geometry
}

func (m *Model) completionOverlayFrameGeometry(chrome completionOverlayChrome, bodyRows int) completionOverlayGeometry {
	height := bodyRows + chrome.rowCount()
	main := m.workspaceLayout().main
	top := max(main.y, main.y+main.height-m.completionBottomHeight()-height)
	return completionOverlayGeometry{
		left:         m.mainColumnX() + inputHorizontalInset,
		top:          top,
		width:        m.completionOverlayRenderedRowWidth(),
		height:       height,
		innerWidth:   m.completionOverlayInnerWidth(),
		candidateTop: top + chrome.candidateOffset(),
		chrome:       chrome,
	}
}

func (g completionOverlayGeometry) contains(mouse tea.Mouse) bool {
	return mouse.X >= g.left &&
		mouse.X < g.left+g.width &&
		mouse.Y >= g.top &&
		mouse.Y < g.top+g.height
}

func (g completionOverlayGeometry) candidateIndexAt(mouse tea.Mouse) (int, bool) {
	if !g.contains(mouse) {
		return 0, false
	}
	row := mouse.Y - g.candidateTop
	if row < 0 || row >= g.candidateCount {
		return 0, false
	}
	return g.windowStart + row, true
}

func (m *Model) pinCompletionWindow(geometry completionOverlayGeometry) {
	m.completionWindow = completionWindowState{
		kind:  geometry.kind,
		start: geometry.windowStart,
	}
}
