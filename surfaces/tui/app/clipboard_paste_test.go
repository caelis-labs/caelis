package tuiapp

import (
	"errors"
	"image"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/charmbracelet/x/ansi"
)

var windowsImageKey = tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl | tea.ModAlt}

func TestClipboardPasteSlowReader(t *testing.T) {
	withClipboardPlatform(t, "windows")
	for _, tc := range []struct {
		name string
		key  tea.KeyPressMsg
		pane bool
	}{
		{"image", windowsImageKey, false},
		{"text fallback", tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl}, false},
		{"child", windowsImageKey, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeClipboardTempImage(t, ".png", encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 32, 16))))
			m := NewModel(Config{NoColor: true, NoAnimation: true})
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 28})
			var child *paneTestClient
			if tc.pane {
				m, child = newPaneTestModel(t)
			}
			m.keys = defaultKeyMapForPlatform("windows", false)
			var sent []Submission
			m.cfg.ExecuteLine = func(s Submission) TaskResultMsg {
				sent = append(sent, s)
				return TaskResultMsg{}
			}
			started, release := make(chan struct{}), make(chan struct{})
			m.cfg.ReadClipboardText = func() (string, error) { return "", nil }
			m.cfg.PasteClipboardImage = func() ([]string, string, error) {
				close(started)
				<-release
				return []string{path}, path, nil
			}
			m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
			returned := make(chan tea.Cmd, 1)
			go func() {
				_, cmd := m.Update(tc.key)
				returned <- cmd
			}()
			var read tea.Cmd
			select {
			case <-started:
				close(release)
				<-returned
				t.Fatalf("%s: Model.Update entered the blocked image reader before returning", tc.key.String())
			case read = <-returned:
				if read == nil {
					t.Fatal("missing paste command")
				}
			}
			result := make(chan tea.Msg, 1)
			go func() { result <- read() }()
			select {
			case <-started:
			case <-result:
				t.Fatal("command returned without reading the image")
			}
			m.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
			m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
			_, repeat := m.Update(tc.key)
			_, enter := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			pendingFrame := m.View().Content
			frame := ansi.Strip(pendingFrame)
			close(release)
			done := <-result
			if repeat != nil || enter != nil || len(m.pendingQueue) != 0 || len(m.submissionDispatches) != 0 || !strings.Contains(frame, "ab") || !strings.Contains(frame, "Pasting") {
				t.Fatalf("pending paste admitted another read/send or blocked editing:\n%s", frame)
			}
			m.Update(done)
			held := tc.key
			held.IsRepeat = true
			if _, cmd := m.Update(held); cmd != nil || m.paste != nil {
				t.Fatal("key repeat started another read")
			}
			completeFrame := m.View().Content
			if !tc.pane {
				updates := renderFullscreenFramesForTest(t, m.width, m.height, pendingFrame, completeFrame)
				assertPhysicalFullscreenFrame(t, m.width, m.height, pendingFrame, updates[:1])
				assertPhysicalFullscreenFrame(t, m.width, m.height, completeFrame, updates)
			}
			if !strings.Contains(ansi.Strip(completeFrame), "[image #1]") {
				t.Fatal("image not rendered")
			}
			_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			runTeaCmds(t, m, send)
			if tc.pane {
				if len(child.requests) != 1 || len(child.requests[0].ContentParts) != 3 || len(sent) != 0 {
					t.Fatalf("wrong child submission: %+v", child.requests)
				}
			} else if len(sent) != 1 || sent[0].Text != "ab" || len(sent[0].Attachments) != 1 || sent[0].Attachments[0].Name != path || sent[0].Attachments[0].Offset != 1 {
				t.Fatalf("wrong submission: %+v", sent)
			}
		})
	}
}

func TestClipboardPasteDiscardedResult(t *testing.T) {
	for _, scenario := range []string{"escape", "clear and recall", "erase and retype", "history round trip", "session round trip", "hide and reopen child", "quit", "undelivered"} {
		t.Run(scenario, func(t *testing.T) {
			rows := []ResumeCandidate{{SessionID: "one"}, {SessionID: "two"}}
			m := newSessionPickerTestModel(t, 100, 24, rows, func(Submission) TaskResultMsg { return TaskResultMsg{} })
			m.currentSessionID = "one"
			if scenario == "hide and reopen child" {
				m, _ = newPaneTestModel(t)
			}
			sender := &ProgramSender{}
			t.Cleanup(sender.Close)
			m.cfg.ProgramSender = sender
			m.keys = defaultKeyMapForPlatform("windows", false)
			path := writeClipboardTempImage(t, ".png", encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 16, 16))))
			m.cfg.PasteClipboardImage = func() ([]string, string, error) { return []string{path}, path, nil }
			m.Update(tea.PasteMsg{Content: "draft"})
			_, read := m.Update(windowsImageKey)
			result := read() // Finished in the worker, still queued for Update.
			switch scenario {
			case "escape":
				m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			case "clear and recall":
				m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
				m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
			case "erase and retype":
				for range len("draft") {
					m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
				}
				if m.textarea.Value() != "" {
					t.Fatal("backspace failed to clear draft")
				}
				m.Update(tea.PasteMsg{Content: "draft"})
			case "history round trip":
				m.appendInputHistory("older", nil)
				m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
				m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
			case "session round trip":
				openSessionPickerForTest(t, m)
				m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
				m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
				if !m.sessionSwitchPending {
					t.Fatal("session selection did not start")
				}
				for i, id := range []string{"two", "one"} {
					m.Update(sessionViewStartMsg{generation: uint64(i + 1), state: appserver.SessionState{SessionID: id}})
					m.Update(sessionHistoryReadyMsg{})
					if m.currentSessionID != id {
						t.Fatal("session did not switch")
					}
				}
			case "hide and reopen child":
				m.Update(tea.KeyPressMsg{Code: tea.KeyF7})
				m.Update(tea.KeyPressMsg{Code: tea.KeyF7})
			case "quit":
				m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
			case "undelivered":
				sender.Close()
			}
			if scenario != "undelivered" {
				m.Update(result)
				if m.paste != nil || len(m.inputAttachments) != 0 {
					t.Fatal("discarded result attached to main draft")
				}
				if scenario == "hide and reopen child" {
					if state := m.subagentOutputOverlay; state == nil || state.editor.Value() != "draft" || len(state.attachments) > 0 {
						t.Fatal("discarded result changed child draft")
					}
				} else if m.textarea.Value() != "draft" {
					t.Fatalf("draft changed to %q", m.textarea.Value())
				}
			}
			if !sender.waitForwarders(time.Second) {
				t.Fatal("clipboard cleanup still pending")
			}
			requireClipboardFileGone(t, path)
		})
	}
}

func requireClipboardFileGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary image retained: %v", err)
	}
}

func TestClipboardPasteFailureAndRetry(t *testing.T) {
	sender := &ProgramSender{}
	defer sender.Close()
	m := NewModel(Config{NoColor: true, NoAnimation: true, ProgramSender: sender})
	m.keys = defaultKeyMapForPlatform("windows", false)
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 24})
	m.Update(tea.PasteMsg{Content: "draft"})
	m.beginLiveTurn(SubmissionModeDefault, false, time.Now())
	png := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 16, 16)))
	original := writeClipboardTempImage(t, ".png", png)
	failed := writeClipboardTempImage(t, ".png", png)
	success := writeClipboardTempImage(t, ".png", png)
	m.cfg.PasteClipboardImage = func() ([]string, string, error) { return []string{original}, "", nil }
	_, first := m.Update(windowsImageKey)
	m.Update(first())
	before := m.textarea.Value()
	m.cfg.PasteClipboardImage = func() ([]string, string, error) { return nil, failed, errors.New("get image: timed out after 8s") }
	_, read := m.Update(windowsImageKey)
	_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if send != nil || len(m.pendingQueue) > 0 {
		t.Fatal("pending paste queued a prompt")
	}
	m.Update(read())
	requireClipboardFileGone(t, failed)
	if !strings.Contains(ansi.Strip(m.View().Content), "get image: timed out after 8s") || m.textarea.Value() != before || len(m.inputAttachments) != 1 || m.inputAttachments[0].Name != original {
		t.Fatal("failure lost the draft or diagnostic")
	}
	m.cfg.PasteClipboardImage = func() ([]string, string, error) { return []string{success}, success, nil }
	_, read = m.Update(windowsImageKey)
	result := read()
	m.Update(result)
	m.Update(result)
	if len(m.inputAttachments) != 2 || m.inputAttachments[0].Name != original || m.inputAttachments[1].Name != success || m.hint != "" {
		t.Fatalf("retry: %v, %q", m.inputAttachments, m.hint)
	}
	if _, err := os.Stat(success); err != nil {
		t.Fatal("accepted image removed before submission")
	}
	sender.Close()
	requireClipboardFileGone(t, success)
	if _, err := os.Stat(original); err != nil {
		t.Fatal("removed an unrelated attachment")
	}
}

func TestClipboardPasteCancelDuringReadThenPasteAgain(t *testing.T) {
	sender := &ProgramSender{}
	defer sender.Close()
	m := NewModel(Config{NoColor: true, NoAnimation: true, ProgramSender: sender,
		HasClipboardImage: func() bool { t.Fatal("superseded probe ran"); return false },
		CancelRunning:     func() bool { t.Fatal("Esc interrupted the live turn"); return false },
	})
	m.keys = defaultKeyMapForPlatform("windows", false)
	m.beginLiveTurn(SubmissionModeDefault, false, time.Now())
	probe := m.probeClipboardImage()
	path := writeClipboardTempImage(t, ".png", encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 12, 12))))
	started, release := make(chan struct{}), make(chan struct{})
	m.cfg.PasteClipboardImage = func() ([]string, string, error) { close(started); <-release; return []string{path}, path, nil }
	_, read := m.Update(windowsImageKey)
	m.Update(probe())
	m.nextClipboardProbe = time.Time{}
	if m.probeClipboardImage() != nil {
		t.Fatal("probe scheduled during paste")
	}
	result := make(chan tea.Msg, 1)
	go func() { result <- read() }()
	<-started
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m.cfg.PasteClipboardImage = func() ([]string, string, error) { return []string{"next.png"}, "", nil }
	_, next := m.Update(windowsImageKey)
	close(release)
	m.Update(<-result)
	requireClipboardFileGone(t, path)
	if m.paste == nil || len(m.inputAttachments) != 0 || !m.turnRunning() {
		t.Fatal("stale reply changed the next paste or live turn")
	}
	m.Update(next())
	if len(m.inputAttachments) != 1 || m.inputAttachments[0].Name != "next.png" {
		t.Fatal("second paste was lost")
	}
}
