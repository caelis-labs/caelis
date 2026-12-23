package tuiapp

import "github.com/caelis-labs/caelis/surfaces/tui/tuikit"

func (m *Model) overlayUsesBorder() bool {
	return m.width >= tuikit.OverlayBorderMinWidth
}

func (m *Model) completionOverlayInnerWidth() int {
	if m.width <= 0 {
		return 44
	}
	return max(1, m.mainColumnWidth()-2*inputHorizontalInset)
}
