package tuiapp

import (
	"context"
	"fmt"
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

func TestSelectorPhysicalFrames(t *testing.T) {
	for _, theme := range []string{"catppuccin-latte", "catppuccin-mocha"} {
		for _, width := range []int{35, 112} {
			t.Run(fmt.Sprintf("%s/%d", theme, width), func(t *testing.T) {
				size := tea.WindowSizeMsg{Width: width, Height: 24}
				team, _ := teamCellTestModel(t)
				model, _ := newModelPickerTestModel(t)
				connect, _ := wizardOverlayFixture(t)
				connect.slashArgCandidates[1].Detail = "Run a local agent over ACP"
				experimental, _ := experimentalModel(t)
				experimental.experimental.snapshot.Effective = nil
				picker := NewModel(Config{NoAnimation: true, ColorProfile: colorprofile.TrueColor})
				picker.submitThemeCommand("/theme")
				plugin := NewModel(Config{Commands: DefaultCommands(), Wizards: DefaultWizards(), NoAnimation: true, SlashArgComplete: func(context.Context, string, string, int) ([]SlashArgCandidate, error) {
					return []SlashArgCandidate{{Value: "install"}, {Value: "marketplace"}, {Value: "manage"}, {Value: "rm"}}, nil
				}})
				runConnectTestCmd(plugin, plugin.openSlashArgPicker("plugin"))
				for _, tc := range []struct {
					m            *Model
					name, action string
				}{
					{team, "team", ""}, {model, "model", ""}, {connect, "Connect", "Continue"}, {plugin, "Plugins", "Continue"}, {picker, "Theme", "Apply"}, {experimental, "Experimental features", "Save"},
				} {
					m := tc.m
					m.Update(size)
					m.applyTheme(tuikit.ResolveSelectedTheme(theme, nil, true, false, colorprofile.TrueColor))
					full := m.View().Content
					assertPhysicalFullscreenFrame(t, width, size.Height, full, renderFullscreenFramesForTest(t, width, size.Height, full))
					var frame string
					switch m {
					case team, model:
						frame = m.renderInputOverlay()
					case experimental:
						frame = m.renderExperimental()
					case picker:
						frame = m.renderThemePicker()
					default:
						frame = m.renderWizardOverlay()
					}
					plain := ansi.Strip(frame)
					t.Logf("%s\n%s", tc.name, plain)
					if strings.ContainsAny(plain, "╭╮╰╯─│") || strings.Count(plain, "> ") != 1 || !strings.Contains(ansi.Strip(full), tc.name) {
						t.Fatalf("unexpected %s frame:\n%s", tc.name, ansi.Strip(full))
					}
					if tc.action == "" {
						if strings.Contains(plain, "/"+tc.name) || strings.Contains(plain, "↑↓") || !strings.HasSuffix(plain, "\n"+strings.Repeat(" ", m.completionOverlayInnerWidth())) {
							t.Fatalf("unexpected %s chrome", tc.name)
						}
						continue
					}
					if !strings.Contains(plain, "["+tc.action+" ↵]") {
						t.Fatalf("missing action in %s", tc.name)
					}
					assertOverlayCellBackgrounds(t, frame, lipgloss.Width(frame), lipgloss.Height(frame), m.theme.ModalBg)
					if m == experimental {
						if !strings.Contains(plain, "Space toggle") || strings.Contains(plain, "Loaded from") || strings.Contains(plain, "No active") || !strings.Contains(plain, "> [x] Async compact") {
							t.Fatal(plain)
						}
						line := styledLineContaining(t, frame, "Async compact")
						screen := uv.NewScreenBuffer(width, 1)
						uv.NewStyledString(line).Draw(screen, screen.Bounds())
						x := strings.Index(ansi.Strip(line), "> ")
						accent := []color.Color{m.theme.Accent}
						if !colorInSet(screen.CellAt(x, 0).Style.Fg, accent) || colorInSet(screen.CellAt(x+3, 0).Style.Fg, accent) || !colorInSet(screen.CellAt(x+6, 0).Style.Fg, accent) {
							t.Fatal("focus must not tint the checkbox")
						}
					}
				}
			})
		}
	}
}
