package tuiapp

import (
	"context"
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

func TestSessionWorkbenchSelectionContrast(t *testing.T) {
	const width, height = 123, 22
	rows := []ResumeCandidate{
		{SessionID: "one", Title: "Review the handoff", Workspace: "/work/clients/core", Failed: true, Unread: true},
		{SessionID: "two", Title: "Check the draft", Workspace: "/other/worktrees/core"},
	}
	for _, name := range []string{"catppuccin-mocha", "catppuccin-latte"} {
		t.Run(name, func(t *testing.T) {
			model := newSessionPickerTestModel(t, width, height, rows, nil)
			model.applyTheme(tuikit.ResolveSelectedTheme(name, nil, true, false, colorprofile.TrueColor))
			openSessionPickerForTest(t, model)
			frame := model.View().Content
			screen := uv.NewScreenBuffer(width, height)
			screen.Method = ansi.GraphemeWidth
			uv.NewStyledString(frame).Draw(screen, screen.Bounds())
			y := sessionPickerScreenRow(model.sessionPicker, 0)
			plain := ansi.Strip(frame)
			lines := strings.Split(plain, "\n")
			for _, label := range []string{"/work/clients/core", "/other/worktrees/core"} {
				if !strings.Contains(plain, label) {
					t.Fatalf("workspace locations missing:\n%s", plain)
				}
			}
			line := lines[y]
			background := model.theme.ListSelectionStyle().GetBackground()
			if diffRenderedContrast(background, model.theme.AppBg) < 4.5 {
				t.Fatal("selection band blends into the list")
			}
			start := model.sessionPicker.layout.rightX
			for x := start; x < start+model.sessionPicker.layout.rightWidth; x++ {
				cell := screen.CellAt(x, y)
				if !colorInSet(cell.Style.Bg, []color.Color{background}) {
					t.Fatalf("selection band breaks at column %d", x)
				}
			}
			for _, text := range []string{"●", "Failed"} {
				index := strings.Index(line, text)
				if index < 0 {
					t.Fatalf("selected row lost %q: %s", text, line)
				}
				cell := screen.CellAt(displayColumns(line[:index]), y)
				if cell.Style.Fg == nil || diffRenderedContrast(cell.Style.Fg, background) < 4.5 ||
					colorInSet(cell.Style.Fg, []color.Color{model.theme.ListSelectionStyle().GetForeground()}) {
					t.Fatalf("selected %s lost its readable semantic color", text)
				}
			}
			model.Update(keyPress("left"))
			frame = model.View().Content
			uv.NewStyledString(frame).Draw(screen, screen.Bounds())
			firstTitle := screen.CellAt(start+5, y)
			otherTitle := screen.CellAt(start+5, sessionPickerScreenRow(model.sessionPicker, 1))
			if firstTitle.Style.Fg == nil || otherTitle.Style.Fg == nil ||
				diffRenderedContrast(firstTitle.Style.Fg, model.theme.AppBg) < 4.5 || diffRenderedContrast(otherTitle.Style.Fg, model.theme.AppBg) < 4.5 ||
				colorInSet(firstTitle.Style.Fg, []color.Color{otherTitle.Style.Fg}) {
				t.Fatal("Session titles are missing distinct readable colors")
			}
		})
	}
}

func TestSessionReadRequiresTheRenderedResultInTheFocusedConversation(t *testing.T) {
	var received []appserver.SessionReadReceipt
	model := NewModel(Config{
		NoAnimation: true, NoColor: true,
		AcknowledgeSessionRead: func(_ context.Context, id string, receipt appserver.SessionReadReceipt) error {
			if id != "result-session" {
				t.Fatalf("acknowledgment targeted %q", id)
			}
			received = append(received, receipt)
			return nil
		},
	})
	model.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	model.currentSessionID = "result-session"
	env := eventstream.Envelope{
		SessionID: "result-session", TurnID: "result-turn", Kind: eventstream.KindSessionUpdate,
		Scope: eventstream.ScopeMain, Final: true,
		Position: &eventstream.FeedPosition{Durable: &eventstream.DurableFeedPosition{Seq: 17}},
		Delivery: &eventstream.Delivery{Mode: eventstream.DeliveryCanonical},
		Update: eventstream.ContentChunk{
			SessionUpdate: eventstream.UpdateAgentMessage, Content: eventstream.TextContent{Type: "text", Text: "Visible response"},
		},
	}
	model.handleACPEventEnvelope(env)
	model.flushPendingViewportSync()
	if model.sessionRead.sequence != 17 {
		t.Fatal("visible result was not tracked")
	}
	picker := &sessionPickerState{}
	model.sessionPicker = picker
	model.View()
	check := sessionReadCheckMsg{generation: model.viewGeneration}
	if cmd := model.acknowledgeRenderedSessionResult(check); cmd != nil {
		t.Fatal("workbench acknowledged a hidden conversation")
	}
	model.sessionPicker = nil
	model.focused = false
	model.View()
	if cmd := model.acknowledgeRenderedSessionResult(check); cmd != nil {
		t.Fatal("unfocused conversation acknowledged a result")
	}
	model.focused = true
	model.View()
	cmd := model.acknowledgeRenderedSessionResult(check)
	if cmd == nil {
		t.Fatal("opening the rendered result did not acknowledge it")
	}
	model.Update(cmd())
	if len(received) != 1 || received[0].ThroughSeq != 17 || model.acknowledgeRenderedSessionResult(check) != nil {
		t.Fatalf("read receipts = %+v", received)
	}
}
