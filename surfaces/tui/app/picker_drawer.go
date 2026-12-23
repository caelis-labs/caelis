package tuiapp

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

const pickerDrawerVisibleItems = 10

type pickerEffortHit struct {
	x        int
	width    int
	midpoint int
}

type pickerModelRowSpec struct {
	hint        string
	name        string
	source      string
	efforts     []string
	effort      string
	effortIndex int
}

type pickerModelTableLayout struct {
	innerWidth      int
	identityWidth   int
	colGap          int
	gaugeWidth      int
	gaugeGap        int
	chevronWidth    int
	effortSlotWidth int
	effortColWidth  int
}

func (m *Model) pickerContext(width int, ancestors []string, title string) string {
	return "  " + tuikit.RenderBreadcrumb(m.theme, max(1, width-2), ancestors, title)
}

func newPickerModelTableLayout(contentWidth int, specs []pickerModelRowSpec) pickerModelTableLayout {
	inner := max(1, contentWidth)
	maxGauge := 0
	maxEffort := 0
	for _, spec := range specs {
		if len(spec.efforts) > 1 {
			maxGauge = max(maxGauge, len(spec.efforts))
		}
		if w := displayColumns(spec.effort); w > maxEffort {
			maxEffort = w
		}
	}

	gaugeWidth, gaugeGap := 0, 0
	if inner >= 60 && maxGauge > 1 {
		gaugeWidth = maxGauge
		gaugeGap = 2
	}
	chevronWidth := 0
	if maxEffort > 0 {
		if inner >= 32 {
			chevronWidth = 2
		} else if inner >= 22 {
			chevronWidth = 1
		}
	}

	minIdentity := min(10, max(4, inner/3))
	maxBudget := max(0, inner-2-2-minIdentity) // prefix(2) + colGap(2)
	effortSlotWidth := chevronWidth*2 + maxEffort
	if maxEffort == 0 {
		effortSlotWidth = 0
	}
	if gaugeWidth+gaugeGap+effortSlotWidth > maxBudget {
		gaugeWidth, gaugeGap = 0, 0
	}
	if effortSlotWidth > maxBudget && chevronWidth > 1 {
		chevronWidth = 1
		effortSlotWidth = chevronWidth*2 + maxEffort
	}
	if effortSlotWidth > maxBudget && chevronWidth > 0 {
		chevronWidth = 0
		effortSlotWidth = maxEffort
	}
	effortColWidth := min(maxBudget, gaugeWidth+gaugeGap+effortSlotWidth)

	colGap := 0
	if effortColWidth > 0 {
		colGap = 2
	}
	maxAllowedIdentity := max(4, inner-2-colGap-effortColWidth)
	maxNaturalIdentity := 0
	for _, spec := range specs {
		w := displayColumns(spec.name)
		if spec.source != "" {
			w += 2 + displayColumns(spec.source)
		}
		if w > maxNaturalIdentity {
			maxNaturalIdentity = w
		}
	}
	identityWidth := maxAllowedIdentity
	if maxNaturalIdentity > 0 {
		identityWidth = min(maxNaturalIdentity, maxAllowedIdentity)
	}

	return pickerModelTableLayout{

		innerWidth:      inner,
		identityWidth:   identityWidth,
		colGap:          colGap,
		gaugeWidth:      gaugeWidth,
		gaugeGap:        gaugeGap,
		chevronWidth:    chevronWidth,
		effortSlotWidth: min(effortSlotWidth, effortColWidth),
		effortColWidth:  effortColWidth,
	}
}

func (m *Model) renderPickerModelRow(
	layout pickerModelTableLayout,
	spec pickerModelRowSpec,
	selected bool,
) (string, pickerEffortHit) {
	nameText, sourceText := fitPickerModelIdentity(spec.name, spec.source, layout.identityWidth)
	identityUsed := displayColumns(nameText)
	if sourceText != "" {
		identityUsed += 2 + displayColumns(sourceText)
	}
	identityTrail := strings.Repeat(" ", max(0, layout.identityWidth-identityUsed))

	baseStyle := m.theme.TextStyle()
	mutedStyle := m.theme.HelpHintTextStyle().Foreground(m.theme.ReadableTextColor(m.theme.CommandSubText, m.theme.AppBg))
	var b strings.Builder
	b.WriteString(m.pickerName(nameText, "", selected))
	if sourceText != "" {
		b.WriteString(baseStyle.Render("  "))
		b.WriteString(mutedStyle.Render(sourceText))
	}
	b.WriteString(baseStyle.Render(identityTrail))

	var hit pickerEffortHit
	if layout.effortColWidth > 0 && layout.colGap > 0 {
		b.WriteString(baseStyle.Render(strings.Repeat(" ", layout.colGap)))
		effortX := 2 + layout.identityWidth + layout.colGap
		effortBlock, midpointOffset := m.renderPickerEffortColumn(layout, spec, selected, baseStyle, mutedStyle)
		b.WriteString(effortBlock)
		if len(spec.efforts) > 1 {
			hit = pickerEffortHit{
				x:        effortX,
				width:    layout.effortColWidth,
				midpoint: effortX + midpointOffset,
			}
		}
	}

	used := 2 + layout.identityWidth + layout.colGap + layout.effortColWidth
	if spec.hint != "" && used+2+displayColumns(spec.hint) <= layout.innerWidth {
		b.WriteString(mutedStyle.Render("  " + spec.hint))
		used += 2 + displayColumns(spec.hint)
	}
	if pad := max(0, layout.innerWidth-used); pad > 0 {
		b.WriteString(baseStyle.Render(strings.Repeat(" ", pad)))
	}
	return b.String(), hit
}

func fitPickerModelIdentity(name, source string, width int) (string, string) {
	if width <= 0 {
		return "", ""
	}
	name = strings.TrimSpace(name)
	source = strings.TrimSpace(source)
	if source == "" {
		return ansi.Truncate(name, width, "…"), ""
	}
	sourceWidth := displayColumns(source)
	if width >= sourceWidth+6 {
		nameBudget := width - sourceWidth - 2
		return ansi.Truncate(name, nameBudget, "…"), source
	}
	return ansi.Truncate(name+"  "+source, width, "…"), ""
}

func (m *Model) renderPickerEffortColumn(
	layout pickerModelTableLayout,
	spec pickerModelRowSpec,
	selected bool,

	baseStyle, mutedStyle lipgloss.Style,
) (string, int) {
	var b strings.Builder
	multi := len(spec.efforts) > 1
	index := spec.effortIndex
	if index < 0 && spec.effort != "" {
		index = slices.Index(spec.efforts, spec.effort)
	}
	if layout.gaugeWidth > 0 {
		if multi && index >= 0 {
			filled := min(layout.gaugeWidth, max(1, index+1))
			total := min(layout.gaugeWidth, len(spec.efforts))
			for step := range filled {
				style := mutedStyle
				if c := m.theme.EffortBlockColor(step, total, m.theme.AppBg); c != nil {
					style = baseStyle.Foreground(c)
				}
				b.WriteString(style.Render("■"))
			}
			for step := filled; step < total; step++ {
				b.WriteString(mutedStyle.Render("□"))
			}
			if pad := layout.gaugeWidth - total; pad > 0 {
				b.WriteString(baseStyle.Render(strings.Repeat(" ", pad)))
			}
		} else {
			b.WriteString(baseStyle.Render(strings.Repeat(" ", layout.gaugeWidth)))
		}
		if layout.gaugeGap > 0 {
			b.WriteString(baseStyle.Render(strings.Repeat(" ", layout.gaugeGap)))
		}
	}

	leftChevron := strings.Repeat(" ", layout.chevronWidth)
	rightChevron := leftChevron
	if selected && multi && layout.chevronWidth > 0 {
		if index > 0 {
			leftChevron = "‹" + leftChevron[1:]
		}
		if index >= 0 && index < len(spec.efforts)-1 {
			rightChevron = rightChevron[1:] + "›"
		}
	}
	labelBudget := max(0, layout.effortSlotWidth-displayColumns(leftChevron)-displayColumns(rightChevron))
	label := ansi.Truncate(spec.effort, labelBudget, "…")
	labelPad := max(0, labelBudget-displayColumns(label))

	b.WriteString(mutedStyle.Render(leftChevron + label + strings.Repeat(" ", labelPad) + rightChevron))
	used := layout.gaugeWidth + layout.gaugeGap + displayColumns(leftChevron) + displayColumns(label) + labelPad + displayColumns(rightChevron)
	if trail := max(0, layout.effortColWidth-used); trail > 0 {
		b.WriteString(baseStyle.Render(strings.Repeat(" ", trail)))
	}
	midpointOffset := layout.gaugeWidth + layout.gaugeGap + displayColumns(leftChevron) + max(1, displayColumns(label)/2)
	return b.String(), midpointOffset
}

func (m *Model) renderPickerSimpleRow(label, detail string, selected bool, contentWidth, labelWidth int) string {
	if labelWidth <= 0 {
		labelWidth = displayColumns(label)
	}
	return m.renderPickerColumnsLine(completionTableRow{identity: label, hint: detail}, labelWidth, max(1, contentWidth-2), selected, m.theme.AppBg)
}

func pickerProviderFromConfigID(modelConfigID string) string {
	source, _, _ := strings.Cut(strings.TrimSpace(modelConfigID), "/")
	return strings.TrimSuffix(strings.TrimSuffix(source, "@default"), "@local")
}
