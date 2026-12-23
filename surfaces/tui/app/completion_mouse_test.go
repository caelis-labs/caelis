package tuiapp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestSlashCompletionMouseHoverUsesSingleSelectionAndPinsWindow(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, numberedSlashCommands("command", 12))
	model.slashIndex = 10
	_, before, ok := model.activeCompletionGeometry()
	if !ok || before.windowStart == 0 {
		t.Fatalf("test requires a shifted completion window, got %+v", before)
	}
	point := completionMouseCandidatePoint(t, model, 0)

	_, _ = model.handleMouse(tea.MouseMotionMsg(point))
	_, after, ok := model.activeCompletionGeometry()
	if !ok {
		t.Fatal("completion geometry unavailable after hover")
	}
	if model.slashIndex != before.windowStart {
		t.Fatalf("slashIndex after hover = %d, want visible first index %d", model.slashIndex, before.windowStart)
	}
	if after.selected != model.slashIndex {
		t.Fatalf("geometry selection = %d, want single model selection %d", after.selected, model.slashIndex)
	}
	if after.windowStart != before.windowStart || after.windowEnd != before.windowEnd {
		t.Fatalf("visible window shifted on hover: before=%+v after=%+v", before, after)
	}
}

func TestSlashCompletionMouseHoverChangesOnlyRenderedSelection(t *testing.T) {
	model := NewModel(Config{
		Commands:     []string{"theme"},
		ColorProfile: colorprofile.TrueColor,
		NoAnimation:  true,
	})
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	model = updated.(*Model)
	model.slashSkillCatalog = []CompletionCandidate{{Value: "alpha"}, {Value: "bravo"}, {Value: "charlie"}}
	model.setInputText("/")
	model.syncTextareaFromInput()
	model.refreshSlashCommands()
	before := model.renderInputOverlay()

	point := completionMouseCandidatePoint(t, model, 2)
	_, _ = model.handleMouse(tea.MouseMotionMsg(point))
	after := model.renderInputOverlay()
	if model.slashIndex != 2 {
		t.Fatalf("slashIndex after hover = %d, want 2", model.slashIndex)
	}
	if before == after {
		t.Fatal("hover did not change the rendered selection style")
	}
	if !strings.Contains(ansi.Strip(before), "> /theme") || !strings.Contains(ansi.Strip(after), "> /bravo") {
		t.Fatalf("selection marker did not follow the hovered command: %s", ansi.Strip(after))
	}
	if strings.Replace(ansi.Strip(before), ">", " ", 1) != strings.Replace(ansi.Strip(after), ">", " ", 1) {
		t.Fatalf("hover changed completion text:\nbefore=%q\nafter=%q", ansi.Strip(before), ansi.Strip(after))
	}
}

func TestSlashCompletionMouseClickAppliesCandidate(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, []string{
		"alpha", "bravo", "charlie", "delta",
	})
	point := completionMouseCandidatePoint(t, model, 3)
	point.Button = tea.MouseLeft

	_, _ = model.handleMouse(tea.MouseClickMsg(point))
	if model.selecting {
		t.Fatal("completion click leaked into viewport text selection")
	}
	point.Button = tea.MouseNone
	_, _ = model.handleMouse(tea.MouseReleaseMsg(point))
	if got := model.textarea.Value(); got != "/charlie " {
		t.Fatalf("textarea after click = %q, want /charlie ", got)
	}
}

func TestSlashCompletionMouseWheelScrollsOverlayNotViewport(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, numberedSlashCommands("command", 12))
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("timeline row %03d", i)
	}
	model.viewport.SetContentLines(lines)

	point := completionMouseCandidatePoint(t, model, 0)
	point.Button = tea.MouseWheelDown
	startedAt := time.Unix(1, 0)
	for index := range 9 {
		handled, _ := model.handleCompletionMouseWheelAt(
			point,
			startedAt.Add(time.Duration(index)*completionWheelPulseInterval),
		)
		if !handled {
			t.Fatal("wheel over completion was not handled")
		}
	}
	if model.slashIndex != 9 {
		t.Fatalf("slashIndex after wheel = %d, want 9", model.slashIndex)
	}
	if got := model.viewport.YOffset(); got != 0 {
		t.Fatalf("viewport YOffset after wheel over completion = %d, want 0", got)
	}

	point.Button = tea.MouseWheelUp
	_, _ = model.handleCompletionMouseWheelAt(point, startedAt.Add(9*completionWheelPulseInterval))
	if model.slashIndex != 8 {
		t.Fatalf("slashIndex after wheel up = %d, want 8", model.slashIndex)
	}
}

func TestSlashCompletionMouseWheelCoalescesRapidPulses(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, numberedSlashCommands("command", 12))
	point := completionMouseCandidatePoint(t, model, 0)
	point.Button = tea.MouseWheelDown
	startedAt := time.Unix(1, 0)

	for _, elapsed := range []time.Duration{0, 5 * time.Millisecond, 10 * time.Millisecond} {
		handled, _ := model.handleCompletionMouseWheelAt(point, startedAt.Add(elapsed))
		if !handled {
			t.Fatal("wheel over completion was not handled")
		}
	}
	if model.slashIndex != 1 {
		t.Fatalf("selection after one rapid wheel pulse cluster = %d, want 1", model.slashIndex)
	}

	_, _ = model.handleCompletionMouseWheelAt(point, startedAt.Add(completionWheelPulseInterval))
	if model.slashIndex != 2 {
		t.Fatalf("selection after sustained wheel interval = %d, want 2", model.slashIndex)
	}

	point.Button = tea.MouseWheelUp
	_, _ = model.handleCompletionMouseWheelAt(point, startedAt.Add(completionWheelPulseInterval+time.Millisecond))
	if model.slashIndex != 1 {
		t.Fatalf("selection after immediate direction reversal = %d, want 1", model.slashIndex)
	}
}

func TestSlashCompletionMouseOutsideOverlayKeepsViewportWheel(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, numberedSlashCommands("command", 12))
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("timeline row %03d", i)
	}
	model.viewport.SetContentLines(lines)
	_, geometry, ok := model.activeCompletionGeometry()
	if !ok {
		t.Fatal("completion geometry unavailable")
	}
	point := tea.Mouse{
		Button: tea.MouseWheelDown,
		X:      geometry.left,
		Y:      maxInt(0, geometry.top-1),
	}

	_, _ = model.handleMouse(tea.MouseWheelMsg(point))
	if model.slashIndex != 0 {
		t.Fatalf("slashIndex after outside wheel = %d, want 0", model.slashIndex)
	}
	if got := model.viewport.YOffset(); got == 0 {
		t.Fatal("outside wheel did not reach the viewport")
	}
}

func TestSlashCompletionMouseClickWorksWithoutBorder(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 79, 30, []string{"alpha", "bravo", "charlie"})
	if model.overlayUsesBorder() {
		t.Fatal("test requires borderless completion overlay")
	}
	point := completionMouseCandidatePoint(t, model, 2)
	point.Button = tea.MouseLeft

	_, _ = model.handleMouse(tea.MouseClickMsg(point))
	_, _ = model.handleMouse(tea.MouseReleaseMsg(point))
	if got := model.textarea.Value(); got != "/bravo " {
		t.Fatalf("textarea after borderless click = %q, want /bravo ", got)
	}
}

func TestSlashCompletionGeometryFitsShortTerminal(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 9, numberedSlashCommands("command", 12))
	_, geometry, ok := model.activeCompletionGeometry()
	if !ok {
		t.Fatal("completion geometry unavailable")
	}
	if geometry.top < 0 {
		t.Fatalf("completion top = %d, want non-negative", geometry.top)
	}
	start, _, _ := model.inputAreaBounds()
	if bottom := geometry.top + geometry.height; bottom != start {
		t.Fatalf("completion bottom = %d, want composer start %d", bottom, start)
	}
	if geometry.candidateCount <= 0 || geometry.candidateCount >= completionOverlayVisibleItems {
		t.Fatalf("visible candidates = %d, want a reduced positive short-terminal window", geometry.candidateCount)
	}
	if !geometry.scroll.Show || !geometry.scroll.CanDown {
		t.Fatalf("short-terminal scroll affordance = %+v, want visible downward scroll", geometry.scroll)
	}
}

func TestCompletionGeometryMatchesRenderedOverlay(t *testing.T) {
	for _, width := range []int{79, 120} {
		t.Run(fmt.Sprintf("width-%d", width), func(t *testing.T) {
			model := newSlashCompletionMouseTestModel(t, width, 30, numberedSlashCommands("command", 12))
			_, geometry, ok := model.activeCompletionGeometry()
			if !ok {
				t.Fatal("completion geometry unavailable")
			}
			rendered := model.renderInputOverlay()
			lines := strings.Split(rendered, "\n")
			if len(lines) != geometry.height {
				t.Fatalf("rendered height = %d, geometry height = %d", len(lines), geometry.height)
			}
			for index, line := range lines {
				if got := displayColumns(line); got > geometry.width {
					t.Fatalf("rendered row %d width = %d, geometry width = %d", index, got, geometry.width)
				}
			}
			for offset, line := range lines {
				plain := strings.TrimSpace(strings.Trim(ansi.Strip(line), "│"))
				plain = strings.TrimPrefix(plain, "> ")
				point := tea.Mouse{X: geometry.left + geometry.width/2, Y: geometry.top + offset}
				index, hit := geometry.candidateIndexAt(point)
				if command := strings.HasPrefix(plain, "/"); hit != command || hit && strings.Fields(plain)[0] != model.slashCandidates[index] {
					t.Fatalf("painted row %q maps to candidate index %d, hit=%v", plain, index, hit)
				}
			}
		})
	}
}

func TestCompletionMouseHoverSupportsSharedOverlayKinds(t *testing.T) {
	tests := []struct {
		name     string
		open     func(*Model)
		selected func(*Model) int
	}{
		{
			name: "mention",
			open: func(model *Model) {
				model.mentionCandidates = []CompletionCandidate{
					{Value: "alpha.go"}, {Value: "bravo.go"},
				}
			},
			selected: func(model *Model) int { return model.mentionIndex },
		},
		{
			name: "slash argument",
			open: func(model *Model) {
				model.setInputText("/model ")
				model.syncTextareaFromInput()
				model.slashArgActive = true
				model.slashArgCommand = "model"
				model.slashArgCandidates = []SlashArgCandidate{
					{Value: "alpha"}, {Value: "bravo"},
				}
			},
			selected: func(model *Model) int { return model.slashArgIndex },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := newCompletionMouseTestModel(t, 120, 40, Config{})
			tt.open(model)
			point := completionMouseCandidatePoint(t, model, 1)

			_, _ = model.handleMouse(tea.MouseMotionMsg(point))
			if got := tt.selected(model); got != 1 {
				t.Fatalf("selection after hover = %d, want 1", got)
			}
		})
	}
}

func TestCompletionMouseClickAppliesSharedOverlayKinds(t *testing.T) {
	t.Run("mention", func(t *testing.T) {
		model := newCompletionMouseTestModel(t, 120, 40, Config{})
		model.setInputText("@")
		model.syncTextareaFromInput()
		model.mentionPrefix = "@"
		model.mentionStart = 0
		model.mentionEnd = 1
		model.mentionCandidates = []CompletionCandidate{
			{Value: "alpha.go"}, {Value: "bravo.go"},
		}

		clickCompletionCandidate(t, model, 1)
		if got := model.textarea.Value(); got != "@bravo.go " {
			t.Fatalf("mention click = %q, want @bravo.go ", got)
		}
	})

	t.Run("slash argument", func(t *testing.T) {
		candidates := []SlashArgCandidate{{Value: "alpha"}, {Value: "bravo"}}
		model := newCompletionMouseTestModel(t, 120, 40, Config{
			SlashArgComplete: func(context.Context, string, string, int) ([]SlashArgCandidate, error) {
				return candidates, nil
			},
		})
		model.setInputText("/model ")
		model.syncTextareaFromInput()
		model.slashArgActive = true
		model.slashArgCommand = "model"
		model.slashArgCandidates = candidates

		clickCompletionCandidate(t, model, 1)
		if got := model.textarea.Value(); got != "/model bravo " {
			t.Fatalf("slash-arg click = %q, want /model bravo ", got)
		}
	})
}

func TestCompletionMousePressRejectsCandidateRefreshAtSameRow(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, []string{"alpha", "bravo"})
	point := completionMouseCandidatePoint(t, model, 0)
	point.Button = tea.MouseLeft
	_, _ = model.handleMouse(tea.MouseClickMsg(point))

	model.slashCandidates = []string{"/bravo", "/alpha"}
	_, _ = model.handleMouse(tea.MouseReleaseMsg(point))
	if got := model.textarea.Value(); got != "/" {
		t.Fatalf("refreshed candidate was wrongly applied: %q", got)
	}
}

func TestCompletionMouseHoverRecoversAfterCandidateShrink(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, []string{"alpha", "bravo", "charlie"})
	point := completionMouseCandidatePoint(t, model, 2)
	_, _ = model.handleMouse(tea.MouseMotionMsg(point))
	model.slashCandidates = model.slashCandidates[:1]

	point = completionMouseCandidatePoint(t, model, 0)
	_, _ = model.handleMouse(tea.MouseMotionMsg(point))
	if model.slashIndex != 0 {
		t.Fatalf("selection after candidate shrink = %d, want 0", model.slashIndex)
	}
}

func TestCompletionMouseBlankChromeConsumesClick(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 120, 40, []string{"alpha", "bravo"})
	_, geometry, ok := model.activeCompletionGeometry()
	if !ok {
		t.Fatal("completion geometry unavailable")
	}
	point := tea.Mouse{
		Button: tea.MouseLeft,
		X:      geometry.left + 1,
		Y:      geometry.top + geometry.height - 1,
	}

	_, _ = model.handleMouse(tea.MouseClickMsg(point))
	_, _ = model.handleMouse(tea.MouseReleaseMsg(point))
	if model.selecting {
		t.Fatal("overlay chrome click leaked into viewport selection")
	}
	if got := model.textarea.Value(); got != "/" {
		t.Fatalf("overlay chrome click changed textarea to %q", got)
	}
}

func newSlashCompletionMouseTestModel(t *testing.T, width int, height int, commands []string) *Model {
	t.Helper()
	model := newCompletionMouseTestModel(t, width, height, Config{})
	model.setCommands([]string{"theme"})
	for _, name := range commands {
		model.slashSkillCatalog = append(model.slashSkillCatalog, CompletionCandidate{Value: name})
	}
	model.setInputText("/")
	model.syncTextareaFromInput()
	model.refreshSlashCommands()
	if len(model.slashCandidates) == 0 {
		t.Fatal("slash completion did not open")
	}
	return model
}

func newCompletionMouseTestModel(t *testing.T, width int, height int, cfg Config) *Model {
	t.Helper()
	cfg.NoColor = true
	cfg.NoAnimation = true
	model := NewModel(cfg)
	updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return updated.(*Model)
}

func completionMouseCandidatePoint(t *testing.T, model *Model, visibleRow int) tea.Mouse {
	t.Helper()
	_, geometry, ok := model.activeCompletionGeometry()
	if !ok {
		t.Fatal("completion geometry unavailable")
	}
	if visibleRow < 0 || visibleRow >= geometry.candidateCount {
		t.Fatalf("visible row %d outside completion geometry %+v", visibleRow, geometry)
	}
	point := tea.Mouse{X: geometry.left + maxInt(1, geometry.width/2)}
	for point.Y = geometry.candidateTop; point.Y < geometry.top+geometry.height; point.Y++ {
		if index, hit := geometry.candidateIndexAt(point); hit && index == geometry.windowStart+visibleRow {
			return point
		}
	}
	t.Fatalf("candidate %d has no point in geometry %+v", visibleRow, geometry)
	return tea.Mouse{}
}

func clickCompletionCandidate(t *testing.T, model *Model, visibleRow int) tea.Cmd {
	t.Helper()
	point := completionMouseCandidatePoint(t, model, visibleRow)
	point.Button = tea.MouseLeft
	_, _ = model.handleMouse(tea.MouseClickMsg(point))
	_, cmd := model.handleMouse(tea.MouseReleaseMsg(point))
	return cmd
}

func TestSlashMenuAnchorsToComposer(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		input         string
	}{{168, 40, "/"}, {44, 16, "\n\n/re"}} {
		t.Run(fmt.Sprintf("%dx%d", tc.width, tc.height), func(t *testing.T) {
			m := newCompletionMouseTestModel(t, tc.width, tc.height, Config{
				Commands:       []string{"help", "resume", "review"},
				CommandDetails: map[string]string{"resume": "Open sessions", "review": "Review changes"},
			})
			m.setInputText(tc.input)
			m.syncTextareaFromInput()
			m.refreshSlashCommands()
			rows := strings.Split(ansi.Strip(m.View().Content), "\n")
			top := len(rows) - len(strings.Split(m.renderInputBar(), "\n")) - 1 // status bar
			if strings.TrimSpace(rows[top-1]) != "" || strings.TrimSpace(rows[top-2]) == "" {
				t.Fatalf("expected exactly one blank row immediately above composer at row %d:\n%s", top, strings.Join(rows, "\n"))
			}
			_, g, ok := m.activeCompletionGeometry()
			if !ok || g.top+g.height != top || !strings.HasPrefix(strings.TrimSpace(rows[g.top]), "> /") {
				t.Fatalf("menu bounds %+v do not match frame:\n%s", g, strings.Join(rows, "\n"))
			}
			if tc.input != "/" && (m.textarea.Height() < 3 || strings.Contains(strings.Join(rows, "\n"), "/help")) {
				t.Fatal("expected a filtered menu over multiline input")
			}
			resume, review := -1, -1
			for y, row := range rows[:top] {
				if strings.Contains(row, "/resume") {
					resume = y
				}
				if strings.Contains(row, "/review") {
					review = y
				}
			}
			column := func(row, text string) int {
				before, _, found := strings.Cut(row, text)
				if !found {
					t.Fatalf("missing %q in %q", text, row)
				}
				return displayColumns(before)
			}
			if resume < 0 || review != resume+1 || column(rows[resume], "Open sessions") != column(rows[review], "Review changes") {
				t.Fatalf("misaligned descriptions:\n%s", strings.Join(rows, "\n"))
			}
			p := tea.Mouse{X: column(rows[review], "/review"), Y: review}
			_, _ = m.Update(tea.MouseMotionMsg(p))
			if m.slashCandidates[m.slashIndex] != "/review" {
				t.Fatal("hover missed painted row")
			}
			p.Button = tea.MouseLeft
			_, _ = m.Update(tea.MouseClickMsg(p))
			_, _ = m.Update(tea.MouseReleaseMsg(p))
			if m.textarea.Value() != "/review " {
				t.Fatalf("clicked review, got %q", m.textarea.Value())
			}
		})
	}
}

func TestSlashMenuStaysClosedAfterPendingRefresh(t *testing.T) {
	for _, key := range []string{"enter", "tab"} {
		t.Run(key, func(t *testing.T) {
			m := newCompletionMouseTestModel(t, 44, 16, Config{Commands: []string{"review"}})
			m.setInputText("/rev")
			m.syncTextareaFromInput()
			m.refreshSlashCommands()
			pending := m.requestCompletionRefresh()
			_, _ = m.Update(keyPress(key))
			_, _ = m.Update(pending())
			if m.textarea.Value() != "/review " || m.slashMenuOpen() {
				t.Fatalf("after %s and delayed refresh: input=%q, candidates=%v", key, m.textarea.Value(), m.slashCandidates)
			}
		})
	}
}
