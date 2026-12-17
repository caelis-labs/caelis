package tuiapp

import (
	"strings"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestTerminalPasteHintOnlyWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewModel(Config{NoColor: true, NoAnimation: true})
		m.Update(tea.WindowSizeMsg{Width: 112, Height: 32})
		check := func(want bool) {
			t.Helper()
			frame := ansi.Strip(m.View().Content)
			if strings.Contains(frame, terminalPasteHint) != want {
				t.Fatalf("expected paste hint visible=%t, got %q", want, frame)
			}
		}
		_, first := m.Update(tea.PasteStartMsg{})
		m.Update(tea.PasteEndMsg{})
		_, second := m.Update(tea.PasteStartMsg{})
		m.Update(first())
		check(false)
		m.Update(second())
		check(true)
		m.Update(tea.PasteEndMsg{})
		check(false)
	})
}
