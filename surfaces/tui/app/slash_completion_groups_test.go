package tuiapp

import (
	"fmt"
	"image/color"

	"runtime"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

func TestSlashCompletionDescriptionContrast(t *testing.T) {
	const width, height = 120, 32
	const description = "Configure participant profiles and system Agents"
	for _, name := range []string{"catppuccin-mocha", "catppuccin-latte"} {
		t.Run(name, func(t *testing.T) {
			model := newCompletionMouseTestModel(t, width, height, Config{Commands: []string{"status", "team"}})
			model.applyTheme(tuikit.ResolveSelectedTheme(name, nil, true, false, colorprofile.TrueColor))
			model.setInputText("/")
			model.syncTextareaFromInput()
			model.refreshSlashCommands()
			for _, selected := range []bool{false, true} {
				if selected {
					_, _ = model.Update(keyPress("down"))
				}
				frame := model.View().Content
				screen := uv.NewScreenBuffer(width, height)
				screen.Method = ansi.GraphemeWidth
				uv.NewStyledString(frame).Draw(screen, screen.Bounds())
				for y, line := range strings.Split(ansi.Strip(frame), "\n") {
					detail := strings.Index(line, description)
					if detail < 0 {
						continue
					}
					command := strings.Index(line, "/team")
					if command < 0 {
						t.Fatalf("missing /team name on description row %q", line)
					}
					left := screen.CellAt(displayColumns(line[:command]), y)
					right := screen.CellAt(displayColumns(line[:detail]), y)
					wantBackground := model.theme.AppBg
					wantName := model.theme.CommandText
					if selected {
						wantName = model.theme.Accent
						marker := screen.CellAt(displayColumns(line[:command])-2, y)
						if !strings.Contains(line, "> /team") || !colorInSet(marker.Style.Fg, []color.Color{wantName}) || !colorInSet(marker.Style.Bg, []color.Color{wantBackground}) {
							t.Fatalf("unexpected marker %q %+v", line, marker.Style)
						}
					}
					wantDetail := model.theme.ReadableTextColor(model.theme.CommandSubText, wantBackground)
					if !colorInSet(left.Style.Bg, []color.Color{wantBackground}) || !colorInSet(right.Style.Bg, []color.Color{wantBackground}) ||
						!colorInSet(right.Style.Fg, []color.Color{wantDetail}) || !colorInSet(left.Style.Fg, []color.Color{wantName}) {
						t.Fatalf("selected=%v: command and description styles = %+v, %+v", selected, left.Style, right.Style)
					}
					break
				}
				if !strings.Contains(ansi.Strip(frame), description) {
					t.Fatalf("missing /team description in frame:\n%s", ansi.Strip(frame))
				}
			}
		})
	}
}

func TestSlashCompletionOrdersCommandsByFunction(t *testing.T) {
	commands := append(DefaultCommands(), "btw", "codex-1")
	slices.Reverse(commands)
	model := newCompletionMouseTestModel(t, 120, 40, Config{Commands: commands})
	model.slashSkillCatalog = []CompletionCandidate{{Value: "lint"}, {Value: "brainstorm"}}
	model.Update(keyPress("/"))

	want := []string{
		"/help",
		"/resume", "/new", "/status", "/compact", "/btw",
		"/model", "/connect", "/disconnect",
		"/team", "/review",
		"/plugin", "/theme", "/experimental",
	}
	if runtime.GOOS == "windows" {
		want = append(want, "/doctor")
	}
	want = append(want, "/quit", "/brainstorm", "/lint")
	if !slices.Equal(model.slashCandidates, want) {
		t.Fatalf("slash candidates = %q, want %q", model.slashCandidates, want)
	}
}

func TestSlashCompletionPlainRowsAndInteraction(t *testing.T) {
	const detail = "Show current provider, model, session, sandbox, and store info"
	for _, size := range [][2]int{{120, 32}, {70, 18}, {40, 16}, {120, 10}} {
		width, height := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
			model := newCompletionMouseTestModel(t, width, height, Config{
				Commands:       []string{"connect", "codex-1"},
				CommandDetails: map[string]string{"connect": detail},
			})
			model.slashSkillCatalog = []CompletionCandidate{
				{Value: "alpha"}, {Value: "context7-mcp", Kind: "Skill", Detail: strings.Repeat("查阅文档 ", 30)},
			}
			model.setInputText("/co")
			model.syncTextareaFromInput()
			model.refreshSlashCommands()
			if !slices.Equal(model.slashCandidates, []string{"/connect", "/context7-mcp"}) {
				t.Fatalf("filtered candidates = %q", model.slashCandidates)
			}
			frame := model.View()
			if frame.MouseMode != tea.MouseModeAllMotion || strings.TrimSpace(model.hintRowText()) != "" {
				t.Fatal("expected hover events and no shortcut hint")
			}
			body := ansi.Strip(model.renderInputOverlay())
			rows := strings.Split(body, "\n")
			if len(rows) != 3 || !strings.HasPrefix(rows[0], "> /connect ") || !strings.HasPrefix(rows[1], "  /context7-mcp ") || strings.TrimSpace(rows[2]) != "" {
				t.Fatalf("expected adjacent candidates and one spacer:\n%s", body)
			}
			if strings.Index(rows[0], "Show") != strings.Index(rows[1], "查阅") || !strings.Contains(rows[0], "Show") || strings.Contains(body, detail) != (width == 120) || !strings.HasSuffix(strings.TrimSpace(rows[1]), "...") {
				t.Fatalf("misaligned or incorrectly clipped details:\n%s", body)
			}
			_, _ = model.Update(keyPress("down"))
			selected := model.View().Content
			frameRows := strings.Split(ansi.Strip(selected), "\n")
			skillRow := frameRows[len(frameRows)-model.composerSectionHeight()-2]
			if model.slashIndex != 1 || !strings.HasPrefix(skillRow, strings.Repeat(" ", model.composerInputColumnOffset())+"> /context7-mcp") {
				t.Fatalf("down missed skill:\n%s", ansi.Strip(selected))
			}
			t.Logf("selected frame:\n%s", strings.Trim(ansi.Strip(selected), "\n"))
			updates := renderFullscreenFramesForTest(t, width, height, frame.Content, selected)
			assertPhysicalFullscreenFrame(t, width, height, selected, updates)
			_, _ = model.Update(keyPress("up"))
			clickCompletionCandidate(t, model, 1)
			if got := model.textarea.Value(); got != "/context7-mcp " {
				t.Fatalf("click inserted %q", got)
			}
		})
	}
}
