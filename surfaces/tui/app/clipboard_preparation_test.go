package tuiapp

import (
	"context"
	"image"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func blockedClipboardImage(t *testing.T, m *Model, key string, width int) (tea.Cmd, chan struct{}) {
	t.Helper()
	data := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, width, 2)))
	release := make(chan struct{})
	m.cfg.systemClipboardImages = func(ctx context.Context, notify func(string)) (clipboardImage, error) {
		notify(key)
		select {
		case <-ctx.Done():
			return clipboardImage{}, ctx.Err()
		case <-release:
		}
		if key == "changed" {
			return clipboardImage{key: "different", data: data}, nil
		}
		return clipboardImage{key: key, data: data}, nil
	}
	_, cmd := m.Update(windowsImageKey)
	if cmd == nil {
		t.Fatal("paste ignored")
	}
	return cmd, release
}

func preparationModel(t *testing.T, execute func(Submission) TaskResultMsg) *Model {
	m := NewModel(Config{Context: t.Context(), NoColor: true, NoAnimation: true, ExecuteLine: execute})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 28})
	m.keys = defaultKeyMapForPlatform("windows", false)
	return m
}

func TestClipboardPreparationOrderedDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent []Submission
		m := preparationModel(t, func(s Submission) TaskResultMsg { sent = append(sent, s); return TaskResultMsg{} })
		a, releaseA := blockedClipboardImage(t, m, "A", 2)
		b, releaseB := blockedClipboardImage(t, m, "B", 3)
		m.Update(b())
		_, watch := m.Update(a())
		if len(m.inputAttachments) != 2 {
			t.Fatalf("lost pending images %v", m.inputAttachments)
		}
		close(releaseB)
		synctest.Wait()
		_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		result := make(chan tea.Msg, 1)
		go func() { result <- send() }()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case msg := <-result:
			t.Fatalf("dispatch before first image: %T", msg)
		default:
		}
		if len(sent) != 0 || !m.turnRunning() {
			t.Fatal("execution crossed preparation barrier")
		}
		close(releaseA)
		dispatch := (<-result).(submissionDispatchMsg)
		_, cmd := m.Update(dispatch)
		if _, dup := m.Update(dispatch); dup != nil {
			t.Fatal("duplicate execution")
		}
		runTeaCmds(t, m, cmd)
		runTeaCmds(t, m, watch)
		if len(sent) != 1 || len(sent[0].Attachments) != 2 {
			t.Fatalf("unexpected executions: %+v", sent)
		}
		for i, item := range sent[0].Attachments {
			cfg, _ := decodeConfig(t, item.Name)
			if cfg.Width != i+2 || item.preparation != nil {
				t.Fatalf("wrong binding %d: %+v", i, item)
			}
		}
	})
}

func TestClipboardPreparationCancellation(t *testing.T) {
	for _, scenario := range []string{"delete", "escape", "sent"} {
		t.Run(scenario, func(t *testing.T) {
			m := preparationModel(t, func(Submission) TaskResultMsg { t.Fatal("cancelled image sent"); return TaskResultMsg{} })
			read, release := blockedClipboardImage(t, m, "A", 3)
			_, watch := m.Update(read())
			job := m.inputAttachments[0].preparation
			var send tea.Cmd
			if scenario == "sent" {
				_, send = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			}
			key := tea.KeyPressMsg{Code: tea.KeyEscape}
			if scenario == "delete" {
				key.Code = tea.KeyBackspace
			}
			m.Update(key)
			if len(m.inputAttachments) != 0 || m.textarea.Value() != "" || m.turnRunning() || len(m.pendingQueue) > 0 {
				t.Fatal("cancellation left a pending send or token")
			}
			if job.ctx.Err() == nil {
				t.Fatal("removed attachment still reading")
			}
			close(release)
			runTeaCmds(t, m, watch)
			runTeaCmds(t, m, send)
		})
	}
}

func TestClipboardPreparationChangedSelection(t *testing.T) {
	for _, next := range []bool{false, true} {
		m := preparationModel(t, func(Submission) TaskResultMsg { t.Fatal("replacement image sent"); return TaskResultMsg{} })
		m.Update(tea.PasteMsg{Content: "original"})
		read, release := blockedClipboardImage(t, m, "changed", 2)
		_, watch := m.Update(read())
		_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if next {
			m.Update(tea.PasteMsg{Content: "new draft"})
		}
		close(release)
		runTeaCmds(t, m, watch)
		runTeaCmds(t, m, send)
		frame := ansi.Strip(m.View().Content)
		if m.turnRunning() || len(m.pendingQueue) > 0 || !strings.Contains(frame, "replace image #1") {
			t.Fatalf("missing failure: %s", frame)
		}
		if next {
			if m.textarea.Value() != "new draft" || len(m.inputAttachments) > 0 {
				t.Fatal("failed send overwrote draft")
			}
		} else {
			if len(m.inputAttachments) != 1 {
				t.Fatal("failed image silently removed")
			}
			m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
			if len(m.inputAttachments) > 0 || m.textarea.Value() != "original" {
				t.Fatal("failed token cannot be removed")
			}
		}
	}
}

func TestClipboardPreparationEarlyEnterAndQueuedFollowup(t *testing.T) {
	var sent []Submission
	m := preparationModel(t, func(s Submission) TaskResultMsg { sent = append(sent, s); return TaskResultMsg{} })
	read, release := blockedClipboardImage(t, m, "A", 2)
	m.Update(tea.PasteMsg{Content: "first"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, first := m.Update(read())
	if !m.turnRunning() || len(m.pendingQueue) != 1 {
		t.Fatal("Enter lost while acquiring selection")
	}
	m.Update(tea.PasteMsg{Content: "second"})
	_, second := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.pendingQueue) != 2 || m.pendingQueue[1].state != pendingPromptQueued || len(m.submissionDispatches) != 1 {
		t.Fatal("follow-up overtook provisional send")
	}
	close(release)
	runTeaCmds(t, m, second)
	runTeaCmds(t, m, first)
	if len(sent) != 2 || sent[0].Text != "first" || len(sent[0].Attachments) != 1 || sent[1].Text != "second" || len(sent[1].Attachments) != 0 {
		t.Fatalf("wrong send order: %+v", sent)
	}
}

func TestClipboardPreparationHeaderBeforePayload(t *testing.T) {
	var announced []string
	buf := clipboardBuffer{onImage: func(key string) { announced = append(announced, key) }}
	for _, part := range []string{"4", "2\nim", "age\n"} {
		if _, err := buf.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if len(announced) != 1 || announced[0] != "42" {
		t.Fatal("missing early header")
	}
	if _, err := buf.Write([]byte("43\nimage\n")); err != nil || len(announced) != 1 {
		t.Fatal("payload announced another image")
	}
}
