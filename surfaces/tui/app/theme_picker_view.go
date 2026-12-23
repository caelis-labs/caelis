package tuiapp

import (
	"image"

	"charm.land/lipgloss/v2"
)

// Theme layout is shared by the centered frame and its mouse hit targets.
type themePickerLayout struct {
	overlayPanel
	start, count int
	hints        []string
}

func (m *Model) themePickerLayout() themePickerLayout {
	panel := m.overlayPanel(60)
	help := m.theme.HelpHintTextStyle()
	hint := "↑↓ / click preview   Esc restore"
	hints := []string{}
	if displayColumns(hint)+11 > panel.inner {
		hints = append(hints, help.Render(truncateTailDisplay("↑↓ / click preview", panel.inner)))
		hint = "Esc restore"
	}
	footer, _ := m.overlayAction(panel.inner, help.Render(hint), "Apply", true, false)
	hints = append(hints, footer)
	p := m.themePicker.prompt
	count := minInt(len(p.choices), maxInt(1, m.height-2*panel.pad-3-len(hints)))
	start := minInt(maxInt(0, p.scrollOffset), maxInt(0, len(p.choices)-count))
	if p.choiceIndex < start {
		start = p.choiceIndex
	} else if p.choiceIndex >= start+count {
		start = p.choiceIndex - count + 1
	}
	return themePickerLayout{overlayPanel: panel, start: start, count: count, hints: hints}
}

func (m *Model) renderThemePicker() string {
	picker := m.themePicker
	p := picker.prompt
	layout := m.themePickerLayout()
	p.scrollOffset = layout.start
	body := []string{m.overlayHeader(layout.inner, nil, p.title, picker.closeButton, true), ""}
	for i := layout.start; i < layout.start+layout.count; i++ {
		label := truncateTailDisplay(p.choices[i].label, max(1, layout.inner-2))
		line := m.pickerName(label, "", i == p.choiceIndex)
		if i == picker.hoverIndex && i != p.choiceIndex {
			line = "  " + m.theme.Tokens().Accent.Underline(true).Render(label)
		}
		body = append(body, line)
	}
	body = append(body, "")
	return m.panelFrame(layout.overlayPanel, append(body, layout.hints...))
}

// Save hit targets only after the picker is placed in the physical frame.
func (m *Model) positionThemePicker(frame string) {
	picker := m.themePicker
	if picker == nil || picker.prompt != m.activePrompt {
		return
	}
	layout := m.themePickerLayout()
	x := maxInt(0, (m.width-lipgloss.Width(frame))/2) + layout.inset
	y := maxInt(0, (m.height-lipgloss.Height(frame))/2) + layout.pad + 2
	picker.geometry = themePickerGeometry{
		closeX: overlayCloseX(x, layout.inner), closeY: y - 2,
		choices: image.Rect(x, y, minInt(m.width, x+layout.inner), minInt(m.height, y+layout.count)),
		start:   layout.start,
	}
}
