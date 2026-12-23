package tuiapp

import "strings"

func (m *Model) wizardCloseEnabled() bool {
	s := m.wizardOverlay
	return !s.pending || s.submitCancel != nil
}

func (m *Model) wizardActionEnabled() bool {
	s := m.wizardOverlay
	if m.isWizardAuthChoice() {
		return len(m.visiblePromptChoices()) > 0
	}
	return !m.wizardBusy() &&
		(s.blocked || s.err != "" || len(s.fields) > 0 || m.wizardRowCount() > 0)
}

type wizardFooterLayout struct {
	lines                  []string
	backWidth, actionWidth int
}

func (m *Model) renderWizardFooter(width int, hint string) wizardFooterLayout {
	s := m.wizardOverlay
	back := "[esc back]"
	if s.pending && s.submitCancel != nil {
		back = "[esc cancel]"
	} else if len(s.parents) == 0 || s.blocked {
		back = "[esc close]"
	}
	hint = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(hint, "esc back"), "esc close"))
	action := m.wizardAction()
	if m.wizardBusy() {
		action = ""
	}
	if displayColumns(back)+displayColumns(action)+6 > width {
		back = "[esc]"
	}
	var layout wizardFooterLayout
	leftWidth := max(0, width-displayColumns(action)-6)
	left := m.overlayButtonStyle(m.wizardCloseEnabled(), s.hovered == "back" || s.pressed == "back").Render(back)
	if hint != "" && displayColumns(back)+2+displayColumns(hint) <= leftWidth {
		left += "  " + m.theme.HelpHintTextStyle().Render(hint)
	}

	focused := len(s.fields) > 0 && s.field == len(s.fields)
	line, w := m.overlayAction(width, left, action, m.wizardActionEnabled(), focused || s.hovered == "action" || s.pressed == "action")
	layout.lines = append(layout.lines, line)
	if m.wizardCloseEnabled() {
		layout.backWidth = displayColumns(back)
	}
	if m.wizardActionEnabled() {
		layout.actionWidth = w
	}
	return layout
}
