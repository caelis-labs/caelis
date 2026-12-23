package tuiapp

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/control/agentbinding"
)

const subagentLabelStart = 2

func subagentPurpose(handle agentbinding.Handle) string {
	switch handle {
	case agentbinding.HandleBreeze:
		return "Quick checks and edits"
	case agentbinding.HandleOrbit:
		return "General work and analysis"
	case agentbinding.HandleZenith:
		return "Design and hard problems"
	case agentbinding.HandleGuardian:
		return "Tool approvals"
	case agentbinding.HandleReviewer:
		return "Review workspace changes"
	}
	return ""
}

func subagentOverviewPurpose(handle agentbinding.Handle, classifierName string) string {
	purpose := subagentPurpose(handle)
	if handle == agentbinding.HandleGuardian && classifierName != "" {
		return purpose + " · +" + classifierName
	}
	return purpose
}

type subagentOverviewWidths struct {
	name, model, purpose int
}

func subagentOverviewColumns(width int, rows []subagentOverlayRow) subagentOverviewWidths {
	name := subagentLabelStart + 8
	model := max(1, width-name-2)
	if width < 46 {
		return subagentOverviewWidths{name: name, model: model}
	}
	longest := 0
	for _, row := range rows {
		longest = max(longest, displayColumns(row.detail+subagentOverviewEffort(row)))
	}
	model = min(max(23, longest), model-14, 41)
	return subagentOverviewWidths{name: name, model: model, purpose: width - name - model - 4}
}

func subagentOverviewEffort(row subagentOverlayRow) string {
	if effort := subagentEffort(row); effort != "" {
		return " [" + effort + "]"
	}
	return ""
}

func subagentEffort(row subagentOverlayRow) string {
	effort := strings.TrimSpace(row.binding.Effort)
	if row.binding.ProfileID == "" || effort == "none" {
		return ""
	}
	return effort
}

func (m *Model) renderSubagentOverviewRow(
	row subagentOverlayRow,
	selected bool,
	width int,
	cols subagentOverviewWidths,
	classifierName string,
) string {
	detail := m.theme.HelpHintTextStyle().Foreground(m.theme.ReadableTextColor(m.theme.CommandSubText, m.theme.AppBg))
	model, effortValue := subagentFitModel(row.detail, subagentOverviewEffort(row), cols.model)
	modelPad := cols.model - displayColumns(model+effortValue)
	line := m.pickerName(subagentCellText(row.label, cols.name-subagentLabelStart), "", selected) + detail.Render("  "+model+effortValue+strings.Repeat(" ", modelPad))
	if cols.purpose > 0 {
		line += detail.Render("  " + subagentCellText(subagentOverviewPurpose(row.handle, classifierName), cols.purpose))
	}
	return padLineToDisplayWidth(line, width)
}

func subagentFitModel(label, effort string, width int) (string, string) {
	budget := width - displayColumns(effort)
	if budget < 7 {
		effort, budget = "", width
	}
	if displayColumns(label) > budget && budget < 22 {
		if _, short, ok := strings.Cut(label, "/"); ok {
			label = short
		}
	}
	return ansi.Truncate(label, budget, "…"), effort
}

func subagentCellText(text string, width int) string {
	if width <= 0 {
		return ""
	}
	return padRightDisplay(ansi.Truncate(strings.TrimSpace(text), width, "…"), width)
}

func subagentViewport(list *subagentList, budget int) (int, int, []int) {
	offsets := make([]int, len(list.rows))
	for i := range offsets {
		offsets[i] = -1
	}
	// Keep the window fixed until the selected row leaves it.
	start := clampInt(list.windowStart, max(0, list.index-budget+1), list.index)
	list.windowStart = start
	return start, min(start+budget, len(list.rows)), offsets
}
