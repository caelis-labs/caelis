package tuiapp

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/x/ansi"
)

// Panel padding is also the origin of the header and pointer targets.
type overlayPanel struct{ width, inner, inset, pad int }

func (m *Model) overlayPanel(preferred int) overlayPanel {
	width := min(preferred, max(1, m.width-4))
	inset, pad := min(3, width/12), 1
	if m.height < 10 {
		pad = 0
	}
	return overlayPanel{width, width - 2*inset, inset, pad}
}

func (m *Model) panelFrame(p overlayPanel, body []string) string {
	style := lipgloss.NewStyle().Width(p.width).Padding(p.pad, p.inset)
	return tuikit.PaintLineBackground(style.Render(strings.Join(body, "\n")), p.width, m.theme.ModalBg)
}

// overlayAction places the primary action against the right edge. Its rendered
// width is the hit target for panels with clickable controls.
func (m *Model) overlayAction(width int, left, label string, enabled, active bool) (string, int) {
	action := ""
	if label != "" {
		action = ansi.Truncate("["+label+" ↵]", width, "…")
	}
	w := displayColumns(action)
	left = ansi.Truncate(left, max(0, width-w-1), "")
	return padLineToDisplayWidth(left, width-w) + m.overlayButtonStyle(enabled, active).Render(action), w
}

func (m *Model) overlayButtonStyle(enabled, active bool) lipgloss.Style {
	if !enabled {
		return m.theme.HelpHintTextStyle()
	}
	if active {
		return m.theme.CommandActiveStyle().Padding(0)
	}
	return m.theme.CommandStyle().Padding(0).Bold(true)
}
