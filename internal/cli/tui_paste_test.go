package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type pasteTestModel struct {
	messages []tea.Msg
}

func (*pasteTestModel) Init() tea.Cmd  { return nil }
func (*pasteTestModel) View() tea.View { return tea.View{} }
func (m *pasteTestModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg.(type) {
	case tea.PasteMsg, tea.MouseMsg, tea.KeyMsg:
		m.messages = append(m.messages, msg)
	}
	return m, nil
}

// Use real Bubble Tea decoding and a virtual clock. Each pipe write finishes
// before the next delay, even if the decoder would normally read ahead.
func runPasteTest(t *testing.T, fn func(func(string), *pasteTestModel)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		in, out := io.Pipe()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		model := new(pasteTestModel)
		options := tuiProgramOptions(in, io.Discard, ctx, 0)
		options = append(options, tea.WithoutRenderer(), tea.WithoutSignals(), tea.WithoutSignalHandler())
		program := tea.NewProgram(model, options...)
		done := make(chan error, 1)
		go func() {
			_, err := program.Run()
			done <- err
		}()
		defer func() {
			cancel()
			_ = out.Close()
			if err := <-done; err != nil && !errors.Is(err, tea.ErrProgramKilled) {
				t.Error(err)
			}
		}()
		send := func(chunk string) {
			if _, err := io.WriteString(out, chunk); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		synctest.Wait()
		fn(send, model)
	})
}

func TestTUIBracketedPasteSplitEnd(t *testing.T) {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	for split := 1; split < len(end); split++ {
		runPasteTest(t, func(send func(string), m *pasteTestModel) {
			send(start + "Hello-Bug" + end[:split])
			time.Sleep(350 * time.Millisecond)
			send(end[split:] + "xyz\x1b[<0;6;30M")
			want := []tea.Msg{
				tea.PasteMsg{Content: "Hello-Bug"},
				tea.KeyPressMsg{Code: 'x', Text: "x"},
				tea.KeyPressMsg{Code: 'y', Text: "y"},
				tea.KeyPressMsg{Code: 'z', Text: "z"},
				tea.MouseClickMsg{X: 5, Y: 29, Button: tea.MouseLeft},
			}
			if !slices.Equal(m.messages, want) {
				t.Errorf("split %d: got %#v", split, m.messages)
			}
		})
	}
}

func TestTUIBracketedPasteLongMultiline(t *testing.T) {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	runPasteTest(t, func(send func(string), m *pasteTestModel) {
		send("\x1b")
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if len(m.messages) != 1 || m.messages[0].(tea.KeyPressMsg).Code != tea.KeyEsc {
			t.Fatal("ordinary ESC delayed", m.messages)
		}
		m.messages = nil
		body := strings.Repeat("一二三🐾\r\n", 4000)
		send(start + body[:1])
		time.Sleep(350 * time.Millisecond)
		send(body[1:10])
		time.Sleep(350 * time.Millisecond)
		send(body[10:])
		for i := range len(end) {
			time.Sleep(350 * time.Millisecond)
			send(end[i : i+1])
		}
		send(start + "second" + end + start + "third" + end + "k")
		if !slices.Equal(m.messages, []tea.Msg{
			tea.PasteMsg{Content: body}, tea.PasteMsg{Content: "second"}, tea.PasteMsg{Content: "third"},
			tea.KeyPressMsg{Code: 'k', Text: "k"},
		}) {
			t.Errorf("incorrect paste contents or ordering (%d events)", len(m.messages))
		}
	})
}

func TestTUIBracketedPasteMissingEnd(t *testing.T) {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	for _, rest := range []string{start + "cancel" + end, "\x03" + end} {
		runPasteTest(t, func(send func(string), m *pasteTestModel) {
			send(start + "unsent" + end[:4])
			time.Sleep(time.Hour)
			send("\r/exit\r\x16\x04\x1b[<0;6;30M")
			time.Sleep(time.Hour)
			synctest.Wait()
			if len(m.messages) != 0 {
				t.Fatal("escaped incomplete paste", m.messages)
			}
			send(rest + "x" + start + "safe" + end)
			if !slices.Equal(m.messages, []tea.Msg{tea.KeyPressMsg{Code: 'x', Text: "x"}, tea.PasteMsg{Content: "safe"}}) {
				t.Errorf("cancel leaked input: %#v", m.messages)
			}
		})
	}
}

func TestTUIBracketedPasteInterrupted(t *testing.T) {
	runPasteTest(t, func(send func(string), m *pasteTestModel) {
		send(ansi.BracketedPasteStart + "unclosed\x1b[20")
		if len(m.messages) != 0 {
			t.Error("partial paste delivered")
		}
	})
}

func TestTUIBracketedPasteSplitStart(t *testing.T) {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	for split := 1; split < len(start); split++ {
		for _, delay := range []time.Duration{0, 350 * time.Millisecond} {
			runPasteTest(t, func(send func(string), m *pasteTestModel) {
				send(start[:split])
				time.Sleep(delay)
				synctest.Wait()
				send(start[split:] + "input\r/exit\r" + end + "k")
				// The ambiguous first one or two bytes remain ordinary keys
				// after the normal timeout. No other marker bytes may leak.
				var want []tea.Msg
				if delay != 0 && split == 1 {
					want = append(want, tea.KeyPressMsg{Code: tea.KeyEsc})
				}
				if delay != 0 && split == 2 {
					want = append(want, tea.KeyPressMsg{Code: '[', Mod: tea.ModAlt})
				}
				want = append(want, tea.PasteMsg{Content: "input\r/exit\r"}, tea.KeyPressMsg{Code: 'k', Text: "k"})
				if !slices.Equal(m.messages, want) {
					t.Errorf("opening split %d, delay %v: %#v", split, delay, m.messages)
				}
			})
		}
	}
}

func TestTUIBracketedPasteOrdinaryInput(t *testing.T) {
	runPasteTest(t, func(send func(string), m *pasteTestModel) {
		send("\x16\x1b[")
		send("<0;6;30M")
		send("\x1b[2")
		send("~")
		want := []tea.Msg{
			tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl},
			tea.MouseClickMsg{X: 5, Y: 29, Button: tea.MouseLeft},
			tea.KeyPressMsg{Code: tea.KeyInsert},
		}
		if !slices.Equal(m.messages, want) {
			t.Errorf("ordinary input changed: %#v", m.messages)
		}
	})
}

func TestTUIBracketedPasteLimit(t *testing.T) {
	const end = ansi.BracketedPasteEnd
	r := pasteReader{active: true, size: maxTerminalPaste - 1}
	check := func(input, want string) {
		t.Helper()
		buf := []byte(input)
		if got := string(r.frame(nil, buf)); got != want {
			t.Fatalf("forwarded %q, want %q", got, want)
		}
	}
	check("x", "78")
	check("y", "!")
	check(strings.Repeat("ignored\r\x04", 1024), "")
	check(end+"j", end+"j")
	if r.active || r.size != 0 || r.discard {
		t.Error("state retained after paste end")
	}
}

func TestTUIBracketedPasteLiteralPrefix(t *testing.T) {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	runPasteTest(t, func(send func(string), m *pasteTestModel) {
		const body = "before\x1b[201;2~\r/exit\r\ufffd"
		send(start + body[:10])
		time.Sleep(350 * time.Millisecond)
		send(body[10:] + end + "x")
		if !slices.Equal(m.messages, []tea.Msg{tea.PasteMsg{Content: body}, tea.KeyPressMsg{Code: 'x', Text: "x"}}) {
			t.Errorf("non-delimiter interpreted: %#v", m.messages)
		}
	})
}
