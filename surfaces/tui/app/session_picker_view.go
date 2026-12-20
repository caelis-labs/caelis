package tuiapp

import (
	"fmt"
	"hash/crc32"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const (
	sessionPickerInset   = 1
	sessionPickerTop     = 2
	sessionPickerBottom  = 2
	sessionPickerDivider = " │ "
)

func (m *Model) sessionPickerView(start time.Time) tea.View {
	m.frameTopTrim = 0
	content := m.renderSessionPicker()
	m.observeRender(time.Since(start), len(content), "sessions")
	view := m.backgroundView(content)
	view.AltScreen, view.ReportFocus = true, true
	view.MouseMode = tea.MouseModeAllMotion
	view.WindowTitle = m.windowTitle()
	return view
}

func (m *Model) renderSessionPicker() string {
	s := m.sessionPicker
	if s == nil || m.height <= 0 || m.width <= 0 {
		return ""
	}
	s.layout = pickerLayout{}
	inset := strings.Repeat(" ", min(sessionPickerInset, (m.width-1)/2))
	width := m.width - 2*len(inset)
	height := m.height - sessionPickerTop - sessionPickerBottom
	if height < 1 || len(s.spaces) == 0 {
		return inset + m.theme.TitleStyle().Render(pickerTruncate("Sessions", width))
	}
	layout := &s.layout
	layout.leftX, layout.rightX = len(inset), len(inset)
	switch {
	case width >= 64:
		layout.leftWidth = clampInt(width/4, 20, 34)
		layout.rightX += layout.leftWidth + displayColumns(sessionPickerDivider)
		layout.rightWidth = width + len(inset) - layout.rightX
	case s.left:
		layout.leftWidth = width
	default:
		layout.rightWidth = width
	}
	border := m.theme.DiffPanelBorderStyle()
	rule := border.Render(strings.Repeat("─", width))
	lines := []string{inset + m.pickerHeader(width), inset + rule}
	if layout.leftWidth > 0 {
		pos := s.scope
		if pos >= pickerFirstWorkspace {
			pos++
		}
		s.navOffset = pickerScroll(s.navOffset, pos, len(s.spaces)+1, height)
	}
	tabs := height > 1
	if layout.rightWidth > 0 {
		if tabs {
			height--
		}
		pos, total := s.index+1, len(s.rows)+1
		if s.pinCount > 0 && s.pinCount < len(s.rows) {
			total++
			if s.index >= s.pinCount {
				pos++
			}
		}
		s.offset = pickerScroll(s.offset, pos, total, height)
	}
	now := time.Now()
	for y := sessionPickerTop; y < m.height-sessionPickerBottom; y++ {
		i := y - sessionPickerTop
		line := ""
		if layout.leftWidth > 0 {
			left := m.pickerNavigation(y, s.navOffset+i)
			line = left + strings.Repeat(" ", max(0, layout.leftWidth-displayColumns(left)))
		}
		if layout.rightWidth > 0 {
			if layout.leftWidth > 0 {
				line += border.Render(sessionPickerDivider)
			}
			if tabs && i == 0 {
				line += m.pickerTabs(y)
			} else {
				if tabs {
					i--
				}
				line += m.pickerLine(y, i, now)
			}
		}
		lines = append(lines, inset+pickerTruncate(line, width))
	}
	footer := m.pickerFooter(width)
	lines = append(lines, inset+rule, inset+footer)
	return strings.Join(lines, "\n")
}

func pickerScroll(offset, pos, total, height int) int {
	return min(clampInt(offset, max(0, pos-height+1), pos), max(0, total-height))
}

func (m *Model) pickerHeader(width int) string {
	s := m.sessionPicker
	tokens := m.theme.Tokens()
	layout := &s.layout
	heading := "Sessions"
	if layout.leftWidth == 0 || layout.rightWidth == 0 {
		heading = "‹ Sessions"
		if s.left {
			heading = "Workspaces ›"
		}
		if !s.editing && s.query == "" {
			layout.add(layout.leftX, 0, min(width, displayColumns(heading)), 0, pickerTarget{action: "switch"})
		}
	}
	title := m.theme.TitleStyle().Render(heading)
	space := s.spaces[s.scope]
	label := space.name
	if s.scope >= pickerFirstWorkspace {
		label = sessionPickerLabel(firstNonEmpty(space.ref.CWD, space.ref.Key))
	}
	if s.query != "" {
		label = "Search results"
	}
	end := ""
	if width >= 32 {
		end = tokens.Accent.Bold(true).Render("  n New")
		layout.add(layout.leftX+width-5, 0, 5, 0, pickerTarget{action: "new"})
	}
	free := width - displayColumns(end)
	search := "/ Search all"
	if free < 32 {
		search = "/ Find"
	}
	if s.editing || s.query != "" {
		if free < 40 {
			title = ""
		}
		w := max(0, free-displayColumns(title)-6)
		query := pickerTail(sessionPickerLabel(s.query), w)
		if s.editing {
			query += "▏"
		}
		search = "/ " + query + " ×"
		layout.add(layout.leftX+free-1, 0, 1, 0, pickerTarget{action: "clear"})
	}
	x := free - displayColumns(search)
	if x < displayColumns(title) {
		return pickerTruncate(title, width)
	}
	layout.add(layout.leftX+x, 0, free-x, 0, pickerTarget{action: "search"})
	if available := x - displayColumns(title) - 3; available > 2 && title != "" && layout.rightWidth > 0 {
		if s.query == "" && available < displayColumns(label) {
			label = space.name
			if s.scope == pickerAll {
				label = "All"
			}
		}
		title += "  " + tokens.ListMeta.Render(pickerTail(label, available))
	}
	return title + strings.Repeat(" ", max(0, x-displayColumns(title))) + tokens.Accent.Render(search) + end
}

func (m *Model) pickerNavigation(y, index int) string {
	s := m.sessionPicker
	width := s.layout.leftWidth
	if index == pickerFirstWorkspace {
		return m.pickerSection("Workspaces", width, false)
	}
	if index > pickerFirstWorkspace {
		index--
	}
	if index >= len(s.spaces) {
		return ""
	}
	space := s.spaces[index]
	target := pickerTarget{action: "scope", ref: space.ref}
	if index < pickerFirstWorkspace {
		target.id = space.name
	}
	s.layout.add(s.layout.leftX, y, width, index, target)
	meta := fmt.Sprint(space.count)
	if index >= pickerFirstWorkspace && space.ref == s.launch && s.launch != (session.WorkspaceRef{}) {
		meta = "Here"
	}
	style, detail := m.theme.TextStyle(), m.theme.Tokens().ListMeta
	prefix := "  "
	if index == s.scope && s.query == "" {
		prefix = "▏ "
		style = m.theme.Tokens().Accent.Bold(true)
		if s.left {
			prefix = "› "
			style = m.theme.ListSelectionStyle()
		}
		detail = style
	}
	label := space.name
	if index == pickerPinned {
		label = "★ Pinned"
	}
	w := max(0, width-displayColumns(meta)-3)
	if index >= pickerFirstWorkspace {
		label = pickerTail(label, w)
	}
	return style.Render(prefix+pickerCell(label, w)) + detail.Render(" "+meta)
}

func (m *Model) pickerTabs(y int) string {
	s := m.sessionPicker
	t := m.theme.Tokens()
	width := s.layout.rightWidth
	if s.query != "" || s.scope == pickerPinned {
		return t.Accent.Bold(true).Render(pluralizeUnit(len(s.rows), "session"))
	}
	line := ""
	for i, name := range []string{"Recent", fmt.Sprintf("All %d", s.spaces[s.scope].count)} {
		action, style := "recent", t.ListMeta
		if i == 1 {
			action = "all"
		}
		if (i == 1) == s.all {
			name = "[" + name + "]"
			style = t.Accent.Bold(true)
		}
		s.layout.add(s.layout.rightX+displayColumns(line), y, displayColumns(name), 0, pickerTarget{action: action})
		line += style.Render(name) + "  "
	}
	if width > 38 {
		line += t.ListMeta.Render(pickerAgeCell("Updated", width-displayColumns(line)))
	}
	return line
}

func (m *Model) pickerSection(label string, width int, pinned bool) string {
	style := m.theme.Tokens().ListMeta
	if pinned {
		style = m.theme.Tokens().Warning
	}
	rule := strings.Repeat("─", max(0, width-displayColumns(label)-1))
	return style.Bold(true).Render(label) + " " + m.theme.DiffPanelBorderStyle().Render(rule)
}

func (m *Model) pickerLine(y, i int, now time.Time) string {
	s := m.sessionPicker
	w := s.layout.rightWidth
	if len(s.rows) == 0 {
		if i != 0 {
			return ""
		}
		label := "No sessions"
		switch {
		case s.loading && !s.loaded:
			label = "Loading sessions…"
		case s.err != "":
			label = "Could not load sessions · r Retry"
		case s.query != "":
			label = "No matches"
		case s.scope == pickerPinned:
			label = "No pinned sessions"
		}
		return m.theme.MutedTextStyle().Render(label)
	}
	pos := s.offset + i
	if s.pinCount > 0 {
		if pos == 0 {
			return m.pickerSection("Pinned", w, true)
		}
		pos--
	}
	if s.pinCount < len(s.rows) {
		if pos == s.pinCount {
			label := "Recent sessions"
			if s.query != "" {
				label = "Matches"
			} else if s.all {
				label = "History"
			}
			return m.pickerSection(label, w, false)
		}
		if pos > s.pinCount {
			pos--
		}
	}
	if pos >= len(s.rows) {
		return ""
	}
	row := s.rows[pos]
	x := s.layout.rightX
	s.layout.add(x+1, y, min(2, w-1), pos, pickerTarget{action: "pin", id: row.SessionID, pinOrder: row.PinOrder})
	s.layout.add(x, y, w, pos, pickerTarget{action: "open", id: row.SessionID})
	return m.renderSessionPickerRow(pos, w, now)
}

func (m *Model) renderSessionPickerRow(index, width int, now time.Time) string {
	s := m.sessionPicker
	row := s.rows[index]
	tokens := m.theme.Tokens()
	style, muted := m.theme.TextStyle(), tokens.ListMeta
	accent, gold := tokens.Accent, tokens.Warning
	titleStyle := m.sessionTitleStyle(row.SessionID)
	prefix, star, dot := " ", " ", " "
	if row.Unread {
		dot = "●"
	}
	label, status := "Inactive", muted
	switch {
	case row.Running:
		label, status = "Active", tokens.Success
	case row.Failed:
		label, status = "Failed", m.theme.ErrorStyle()
	case row.Unread:
		label, status = "Ready", accent
	}
	if !s.left && !s.editing && index == s.index {
		style = m.theme.ListSelectionStyle()
		titleStyle, muted = style, style
		prefix, star = "›", "☆"
		selected := func(base lipgloss.Style) lipgloss.Style {
			if style.GetReverse() {
				return style
			}
			return style.Foreground(m.theme.ReadableTextColor(base.GetForeground(), style.GetBackground()))
		}
		accent, gold = selected(accent), selected(gold)
		if row.Running || row.Failed || row.Unread {
			status = selected(status)
		} else {
			status = style
		}
	}
	if row.PinOrder != 0 {
		star = "★"
	}
	title := sessionPickerTitle(row)

	sourceWidth, statusWidth, ageWidth := 0, 9, 7
	if width >= 48 && (s.scope < pickerFirstWorkspace || s.query != "") && row.workspaceRef() != (session.WorkspaceRef{}) {
		sourceWidth = min(18, width/4)
	}
	if width < 42 && !row.Running && !row.Failed && !row.Unread {
		statusWidth = 0
	}
	if width < 32 {
		ageWidth = 5
		statusWidth = 0
		if row.Running || row.Failed {
			statusWidth = 7
			if width < 22 {
				statusWidth = 0
				dot, accent = "▶", status
				if row.Failed {
					dot = "!"
				}
			}
		}
	}
	if width < 14 {
		ageWidth = 0
	}
	titleWidth := max(0, width-5-sourceWidth-statusWidth-ageWidth)
	if row.SessionID == m.currentSessionID && titleWidth >= 20 {
		title = pickerTruncate(title, titleWidth-len(" (current)")) + " (current)"
	}
	line := style.Render(prefix) + gold.Render(star+" ") + accent.Render(dot) + titleStyle.Render(" "+pickerCell(title, titleWidth))
	if sourceWidth > 0 {
		line += muted.Render(" " + pickerCell(pickerTail(s.names[row.workspaceRef()], sourceWidth-1), sourceWidth-1))
	}
	if statusWidth > 0 {
		line += status.Render(pickerAgeCell(label, statusWidth))
	}
	if ageWidth > 0 {
		line += muted.Render(pickerAgeCell(sessionPickerAge(row.UpdatedAt, now), ageWidth))
	}
	return line
}

func (m *Model) pickerFooter(width int) string {
	s := m.sessionPicker
	hint := "↑↓ Select  ←→ Pane  Enter Open  p Pin  Tab Recent/All  / Search  n New  Esc Back"
	if width < displayColumns(hint) {
		hint = "←→ Pane  Enter Open  p Pin  Tab All  / Find  n New  Esc Back"
	}
	if width < displayColumns(hint) {
		hint = "←→ Pane  p Pin  Tab All  / Find  n New"
	}
	if width < displayColumns(hint) {
		hint = "←→ Pane  p Pin  Tab  n New"
	}
	if width < displayColumns(hint) {
		hint = "←→  p Pin  Tab  n New"
	}
	if s.scope == pickerPinned {
		hint = "←→ Pane  p Unpin  n New  Esc Back"
	} else if s.all {
		hint = strings.Replace(hint, "Tab All", "Tab Recent", 1)
	}
	switch {
	case s.pinError != "":
		hint = s.pinError
	case s.err != "":
		hint = "Refresh failed · r Retry · Esc Back"
	case m.sessionPinPending:
		hint = "Saving pin…"
	case s.editing:
		hint = "↓ / Enter Results  Esc Clear"
	case s.left:
		hint = "↑↓ Workspace  → / Enter Sessions  n New  / Search  Esc Back"
		if width < displayColumns(hint) {
			hint = "→ Sessions  n New  / Find"
		}
	case s.query != "":
		hint = "Esc Clear  Enter Open  p Pin  / Edit  n New"
	}
	return m.theme.Tokens().ListMeta.Render(pickerTruncate(hint, width))
}

func (m *Model) sessionTitleStyle(sessionID string) lipgloss.Style {
	titles := m.theme.Tokens().SessionTitles
	return titles[crc32.ChecksumIEEE([]byte(sessionID))%uint32(len(titles))]
}

func pickerCell(text string, width int) string {
	text = pickerTruncate(text, width)
	return text + strings.Repeat(" ", max(0, width-displayColumns(text)))
}

func pickerAgeCell(text string, width int) string {
	text = pickerTruncate(text, width)
	return strings.Repeat(" ", max(0, width-displayColumns(text))) + text
}

func pickerTail(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if columns := displayColumns(text); columns > width {
		return pickerTruncate(ansi.TruncateLeft(text, columns-width+1, "…"), width)
	}
	return text
}

func pickerTruncate(text string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(text, width, "…")
}
