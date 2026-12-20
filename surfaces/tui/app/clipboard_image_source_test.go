package tuiapp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/charmbracelet/x/ansi"
)

func TestClipboardImageFileReferences(t *testing.T) {
	for _, input := range []string{
		"https://example.org/image.png", "file://remote/path.jpg", "file:////remote/image.png", "file:///%2Fremote/a.png", "file:relative.png", "file:///notes.txt",
		"file:///bad%00.png", "file:///bad%zz.png", "file:///one.jpg\nfile:///two.jpg", "/tmp/plain.png",
	} {
		if src := linuxClipboardFile(input); src.key != "" {
			t.Errorf("accepted %q", input)
		}
	}
	for _, path := range []string{`\\server\share\photo.png`, `\\?\C:\picture.png`, `C:relative.png`, `C:\folder\doc.txt`, `C:\file:alt.png`} {
		if windowsClipboardFile("1", path).key != "" {
			t.Errorf("accepted %q", path)
		}
	}
	if src := linuxClipboardFile("copy\r\n#comment\r\nfile://localhost/dir/a%20b%2520.PNG\r\n"); src.path != "/dir/a b%20.PNG" {
		t.Errorf("path %q", src.path)
	}
}

func TestClipboardFileSnapshotAndLimits(t *testing.T) {
	data := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 5, 4)))
	original := writeClipboardTempImage(t, ".png", data)
	src := clipboardFile("1", original)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := src.attach(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	names, temp, err := src.attach(t.Context())
	if err != nil || len(names) != 1 || temp != names[0] || temp == original {
		t.Fatalf("snapshot %v %v", names, err)
	}
	cleanupPath(t, temp)
	if err := os.Truncate(original, appserver.MaxPromptImageBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.attach(t.Context()); !errors.Is(err, errClipboardImageResourceLimit) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(temp); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("copy changed %v", err)
	}
	if err := os.WriteFile(original, data[:len(data)-1], 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.attach(t.Context()); !errors.Is(err, errClipboardImageRead) {
		t.Fatal(err)
	}
	if _, err := os.Stat(original); err != nil {
		t.Fatal(err)
	}
	if _, err := readClipboardFile(filepath.Dir(original)); !errors.Is(err, errClipboardImageRead) {
		t.Fatal(err)
	}
}

func TestClipboardHintLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewModel(Config{NoColor: true, NoAnimation: true})
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
		m.keys = defaultKeyMapForPlatform("darwin", false)
		key := "first"
		reads := 0
		m.cfg.systemClipboardImages = func(_ context.Context, notify func(string)) (clipboardImage, error) {
			src := clipboardImage{key: key}
			if notify != nil {
				reads++
				src.data = encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 2, 3)))
			}
			return src, nil
		}
		probe := func() tea.Msg { m.nextClipboardProbe = time.Time{}; return m.probeClipboardImage()() }
		hint := func(want bool) {
			t.Helper()
			frame := ansi.Strip(m.View().Content)
			if strings.Contains(frame, "ctrl+v paste image") != want {
				t.Fatalf("hint=%t expected:\n%s", want, frame)
			}
		}
		m.Update(probe())
		hint(true)
		time.Sleep(clipboardHintDuration / 2)
		m.Update(probe())
		hint(true)
		time.Sleep(clipboardHintDuration / 2)
		hint(false)
		m.Update(probe())
		hint(false)
		key = "second"
		m.Update(probe())
		hint(true)
		if reads != 0 {
			t.Fatal("probe read image")
		}
		stale := probe()
		for i := 1; i <= 2; i++ {
			_, cmd := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
			runTeaCmds(t, m, cmd)
			if len(m.inputAttachments) != i || reads != i {
				t.Fatal("lost repeated paste")
			}
			cleanupPath(t, m.inputAttachments[i-1].Name)
			hint(false)
			m.Update(stale)
			m.Update(probe())
			hint(false)
		}
		m.cfg.ExecuteLine = func(Submission) TaskResultMsg { return TaskResultMsg{} }
		_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		runTeaCmds(t, m, send)
		if len(m.inputAttachments) != 0 {
			t.Fatal("draft not sent")
		}
		m.Update(probe())
		hint(false)
		key = "third"
		m.Update(probe())
		if m.clipboardImageHint() == "" {
			t.Fatal("new image after send not announced")
		}
	})
}

func TestClipboardPasteFeedbackAndText(t *testing.T) {
	for _, child := range []bool{false, true} {
		m := NewModel(Config{NoColor: true, NoAnimation: true})
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
		if child {
			m, _ = newPaneTestModel(t)
		}
		m.keys = defaultKeyMapForPlatform("darwin", false)
		m.cfg.systemClipboardImages = func(context.Context, func(string)) (clipboardImage, error) { return clipboardImage{}, nil }
		text := ""
		m.cfg.ReadClipboardText = func() (string, error) { return text, nil }
		paste := func() {
			_, cmd := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
			m.Update(cmd())
		}
		paste()
		if frame := ansi.Strip(m.View().Content); !strings.Contains(frame, "copy one image") {
			t.Fatalf("missing feedback:\n%s", frame)
		}
		text = "file:///tmp/plain.png"
		paste()
		got := m.textarea.Value()
		if child {
			got = m.subagentOutputOverlay.editor.Value()
		}
		if got != text || len(m.inputAttachments) != 0 {
			t.Fatalf("text changed to %q", got)
		}
	}
}

func TestClipboardPaneImageHintAndSubmission(t *testing.T) {
	m, client := newPaneTestModel(t)
	descriptor := m.subagentRosterTasks["spawn-breeze"]
	descriptor.Running = false
	descriptor.State = "completed"
	m.subagentRosterTasks["spawn-breeze"] = descriptor
	m.keys = defaultKeyMapForPlatform("darwin", false)
	data := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 4, 5)))
	original := writeClipboardTempImage(t, ".png", data)
	m.cfg.systemClipboardImages = func(context.Context, func(string)) (clipboardImage, error) { return clipboardFile("1", original), nil }
	m.Update(m.probeClipboardImage()())
	if frame := ansi.Strip(m.View().Content); strings.Count(frame, "ctrl+v paste image") != 1 {
		t.Fatalf("missing or duplicated pane hint:\n%s", frame)
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	_, watch := m.Update(cmd())
	frame := ansi.Strip(m.View().Content)
	state := m.subagentOutputOverlay
	if strings.Contains(frame, "paste image") || !strings.Contains(frame, "[image #1]") || len(state.attachments) != 1 || len(m.inputAttachments) > 0 {
		t.Fatalf("incorrect pane attachment:\n%s", frame)
	}
	runTeaCmds(t, m, watch)
	temp := state.attachments[0].Name
	if temp == original {
		t.Fatal("source used as temp")
	}
	cleanupPath(t, temp)
	_, send := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runTeaCmds(t, m, send)
	if len(client.requests) != 1 || len(client.requests[0].ContentParts) != 1 || client.requests[0].ContentParts[0].Data != base64.StdEncoding.EncodeToString(data) {
		t.Fatal("image did not reach child submission")
	}
	m.nextClipboardProbe = time.Time{}
	m.Update(m.probeClipboardImage()())
	if m.clipboardImageHint() != "" {
		t.Fatal("hint revived on send")
	}
}
