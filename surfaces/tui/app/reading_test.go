package tuiapp

import (
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestTerminalCanvasLifetime(t *testing.T) {
	t.Setenv("CAELIS_THEME", "auto")
	for _, bg := range []color.RGBA{{48, 52, 70, 255}, {250, 250, 250, 255}} {
		m := NewModel(Config{SyncBackground: true, ColorProfile: colorprofile.TrueColor})
		m.Update(tea.WindowSizeMsg{Width: 96, Height: 32})
		m.Update(tea.BackgroundColorMsg{Color: bg})
		if m.View().BackgroundColor != nil || m.BackgroundRestoreSequence() != "" {
			t.Fatal("Terminal took ownership")
		}
		for _, name := range []string{"catppuccin", "catppuccin-latte", "catppuccin-mocha", "dracula", "nord"} {
			m.submitThemeCommand("/theme " + name)
			view := m.View()
			if view.BackgroundColor == nil || !colorInSet(view.BackgroundColor, []color.Color{m.theme.AppBg}) || !strings.Contains(view.Content, sgrBackgroundCode(t, m.theme.ComposerBg)) {
				t.Fatalf("%s canvas or composer missing", name)
			}
			m.Update(tea.BackgroundColorMsg{Color: view.BackgroundColor})
			if m.terminalBg != bg || m.requestTerminalBackgroundCmd() != nil {
				t.Fatal("preview replaced original sample")
			}
		}
		m.submitThemeCommand("/theme auto")
		m.submitThemeCommand("/theme")
		for range 2 {
			m.handleKey(keyPress("down"))
		}
		settleThemePreview(t, m)
		latte := m.View().BackgroundColor
		if latte == nil || m.theme.IsDark {
			t.Fatal("explicit Latte lost light intent")
		}
		m.handleKey(keyPress("esc"))
		if m.View().BackgroundColor != bg {
			t.Fatal("cancel lost original")
		}
		m.submitThemeCommand("/theme")
		for range 2 {
			m.handleKey(keyPress("down"))
		}
		m.handleKey(keyPress("enter"))
		if m.View().BackgroundColor != latte || m.BackgroundRestoreSequence() != ansi.SetBackgroundColor(*colorToAnsiPtr(bg)) {
			t.Fatal("apply or exit restore")
		}
	}
}

func TestReadingCodeAndListCells(t *testing.T) {
	theme := tuikit.ResolveThemeWithState(true, false, colorprofile.TrueColor)
	render := func(s string) string { return glamourRenderNarrative(s, 24, theme, tuikit.LineStyleAssistant) }
	if !strings.Contains(render("## Heading"), "38;2;169;199;255") {
		t.Fatal("heading lost inherited color")
	}
	for _, raw := range []string{"- alpha beta gamma delta epsilon", "10. alpha beta gamma delta epsilon"} {
		indent := strings.IndexByte(raw, ' ') + 1
		lines := strings.Split(strings.TrimSpace(ansi.Strip(render(raw))), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[1], strings.Repeat(" ", indent)) || !strings.Contains(lines[1], "epsilon") {
			t.Fatalf("list %q", lines)
		}
	}
	const src = "func Label() string {\n    return \"hello\"\n}"
	block := render("```go\n" + src + "\n```")
	for _, want := range []string{"38;2;242;175;202", "38;2;169;199;255", "38;2;166;218;170", sgrBackgroundCode(t, theme.CodeBlockBg), sgrBackgroundCode(t, theme.TableBorder)} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %s in %q", want, block)
		}
	}
	rows := glamourNarrativeRows("test", "```go\n"+src+"\n```", "", tuikit.LineStyleAssistant, 24, theme)
	if got := strings.Join(renderedPlainRows(rows), "\n"); got != src {
		t.Fatalf("copy %q", got)
	}
	for _, lang := range []string{"", "unknown-language"} {
		if strings.Contains(render("```"+lang+"\n#!/bin/bash\nif true; then\n```"), "38;2;242;175;202") {
			t.Fatal("inferred lexer")
		}
	}
}

func TestBackgroundWithoutTerminalControl(t *testing.T) {
	for _, bg := range []color.RGBA{{48, 52, 70, 255}, {250, 250, 250, 255}} {
		m := NewModel(Config{ColorProfile: colorprofile.TrueColor})
		m.Update(tea.WindowSizeMsg{Width: 96, Height: 32})
		m.Update(tea.BackgroundColorMsg{Color: bg})
		for _, opt := range tuikit.ThemeOptions(colorprofile.TrueColor, false) {
			m.submitThemeCommand("/theme " + opt.Name)
			frame := m.backgroundView("example")
			if frame.BackgroundColor != nil || m.BackgroundRestoreSequence() != "" {
				t.Fatal("uncontrolled terminal changed")
			}
			painted := frame.Content != "example"
			if painted != (m.theme.IsDark != m.terminalDark) {
				t.Fatalf("%s on %v, painted %t", opt.Name, bg, painted)
			}
		}
	}
}

func TestReadingLongCodePreservesIndentAndGraphemes(t *testing.T) {
	src := "    " + strings.Repeat("界a", 30)
	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256, colorprofile.ANSI, colorprofile.NoTTY} {
		theme := tuikit.ResolveThemeWithState(true, profile == colorprofile.NoTTY, profile)
		rows := glamourNarrativeRows("test", "```text\n"+src+"\n```", "", tuikit.LineStyleAssistant, 13, theme)
		if got := strings.Join(renderedPlainRows(rows), ""); got != src {
			t.Fatalf("%v: %q", profile, got)
		}
		for _, row := range rows {
			if ansi.StringWidth(row.Styled) > 13 || (theme.NoColor && strings.Contains(row.Styled, "\x1b[")) {
				t.Fatalf("%v: %q", profile, row.Styled)
			}
		}
	}
}
