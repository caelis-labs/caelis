package tuiapp

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestCompletionListDoesNotRenderEarlierOrMoreLines(t *testing.T) {
	model := newSlashCompletionMouseTestModel(t, 100, 30, numberedSlashCommands("command", 12))
	for i := 0; i < 10; i++ {
		_, _ = model.handleSlashCommandKey(keyPress("down"))
	}

	rendered := ansi.Strip(model.renderInputOverlay())
	if strings.Contains(rendered, "earlier") || strings.Contains(rendered, "more") {
		t.Fatalf("renderInputOverlay() = %q, should not contain scroll text rows", rendered)
	}
}

func numberedSlashCommands(prefix string, count int) []string {
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, fmt.Sprintf("%s-%02d", prefix, i))
	}
	return out
}

func TestPromptChoiceTabDoesNotMoveSelection(t *testing.T) {
	model := NewModel(Config{Commands: DefaultCommands()})
	model.activePrompt = newPromptState(PromptRequestMsg{
		Title:      "Approval Required",
		Choices:    []PromptChoice{{Label: "allow", Value: "allow"}, {Label: "deny", Value: "deny"}},
		Filterable: true,
		Response:   make(chan PromptResponse, 1),
	})
	model.activePrompt.choiceIndex = 0

	model.handlePromptChoiceKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab}))
	if got := model.activePrompt.choiceIndex; got != 0 {
		t.Fatalf("choiceIndex after tab = %d, want unchanged", got)
	}
	if got := string(model.activePrompt.filter); got != "" {
		t.Fatalf("filter after tab = %q, want unchanged", got)
	}
}

func TestPromptChoiceFilterAcceptsJAndK(t *testing.T) {
	model := NewModel(Config{Commands: DefaultCommands()})
	model.activePrompt = newPromptState(PromptRequestMsg{
		Title:      "Manage plugins",
		Choices:    []PromptChoice{{Label: "jupiter", Value: "jupiter"}, {Label: "kilo", Value: "kilo"}},
		Filterable: true,
		Response:   make(chan PromptResponse, 1),
	})

	model.handlePromptChoiceKey(keyPress("j"))
	if got := string(model.activePrompt.filter); got != "j" {
		t.Fatalf("filter after j = %q, want j", got)
	}
	model.handlePromptChoiceKey(keyPress("k"))
	if got := string(model.activePrompt.filter); got != "jk" {
		t.Fatalf("filter after k = %q, want jk", got)
	}
}
