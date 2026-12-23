package tuiapp

import (
	"image/color"
	"strings"
)

func completionCandidateDisplay(candidate CompletionCandidate) string {
	display := strings.TrimSpace(candidate.Display)
	if display != "" {
		return display
	}
	return strings.TrimSpace(candidate.Value)
}

func padLineToDisplayWidth(text string, width int) string {
	if pad := width - displayColumns(text); pad > 0 {
		return text + strings.Repeat(" ", pad)
	}
	return text
}

func (m *Model) completionRowInnerWidth() int { return max(1, m.completionOverlayInnerWidth()-2) }

// Keep the focus indicator and name independent of checked state and metadata.
func (m *Model) pickerName(name, mark string, focused bool) string {
	prefix, style := "  ", m.theme.TextStyle()
	if focused {
		prefix, style = "> ", m.theme.Tokens().Accent
	}
	return style.Render(prefix) + m.theme.TextStyle().Render(mark) + style.Render(name)
}

type completionTableRow struct {
	identity string
	mark     string
	hint     string
}

func (m *Model) renderCompletionTextLine(display string, detail string, selected bool) string {
	return m.renderPickerColumnsLine(completionTableRow{identity: strings.TrimSpace(display), hint: detail}, displayColumns(display), m.completionRowInnerWidth(), selected, m.theme.AppBg)
}

func (m *Model) renderCompletionTableLines(geometry completionOverlayGeometry, rows []completionTableRow) []string {
	innerWidth := m.completionRowInnerWidth()
	identityWidth := completionTableIdentityWidth(rows, innerWidth)
	lines := make([]string, 0, len(rows))
	for i, row := range rows {
		selected := geometry.windowStart+i == geometry.selected
		row.identity = strings.TrimSpace(row.identity)
		row.hint = strings.Join(strings.Fields(row.hint), " ")
		lines = append(lines, m.renderPickerColumnsLine(row, identityWidth, innerWidth, selected, m.theme.AppBg))
	}
	return lines
}

func (m *Model) renderPickerColumnsLine(row completionTableRow, identityWidth, innerWidth int, selected bool, bg color.Color) string {
	identity, hint, mark := row.identity, row.hint, row.mark
	if hint == "" || identityWidth <= 0 || identityWidth+2 >= innerWidth {
		identityWidth = innerWidth
	}
	identityWidth = min(identityWidth, innerWidth)
	name := truncateTailDisplay(identity, max(0, identityWidth-len(mark)))
	line := m.pickerName(name, mark, selected)
	if budget := innerWidth - identityWidth - 2; budget > 0 && hint != "" {
		line = padLineToDisplayWidth(line, identityWidth+4) + m.theme.HelpHintTextStyle().Foreground(m.theme.ReadableTextColor(m.theme.CommandSubText, bg)).Render(truncateTailDisplay(hint, budget))
	}
	return padLineToDisplayWidth(line, innerWidth+2)
}

func completionTableIdentityWidth(rows []completionTableRow, innerWidth int) int {
	if innerWidth <= 0 {
		return 1
	}
	maxIdentity := 0
	hasHint := false
	for _, row := range rows {
		maxIdentity = maxInt(maxIdentity, displayColumns(row.mark+strings.TrimSpace(row.identity)))
		if strings.TrimSpace(row.hint) != "" {
			hasHint = true
		}
	}
	if !hasHint || maxIdentity <= 0 {
		return innerWidth
	}
	separator := 2
	minHint := minInt(16, maxInt(8, innerWidth/5))
	maxAllowed := maxInt(8, innerWidth-separator-minHint)
	return minInt(maxIdentity, maxAllowed)
}
