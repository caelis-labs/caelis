package tuiapp

import (
	"bytes"
	"context"
	"image"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/image/tiff"
)

// Only the unique test pasteboard is populated. No access to the general
// pasteboard is needed, including on failure.
func TestMacClipboardImage(t *testing.T) {
	const fixture = `
ObjC.import('AppKit')
function run(argv) {
 const board = $.NSPasteboard.pasteboardWithName(argv[0])
 if (argv.length === 1) {board.releaseGlobally; return}
 board.clearContents
 const data = $.NSData.dataWithContentsOfFile(argv[2])
 if (!board.setDataForType(data,argv[1])) throw Error("pasteboard write failed")
}
`
	dir := t.TempDir()
	board := "org.caelis.test." + filepath.Base(filepath.Dir(dir)) + "." + filepath.Base(dir)
	if !macNamedPasteboardAvailable(t, board) {
		t.Skip("named macOS pasteboard is unavailable in this test environment")
	}
	set := func(args ...string) {
		t.Helper()
		out, err := exec.Command("osascript", append([]string{"-l", "JavaScript", "-e", fixture, board}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
	}
	defer set()
	src := image.NewNRGBA(image.Rect(0, 0, 2304, 1152))
	png := encodePNG(t, src)
	path := filepath.Join(dir, "测试 a #1.png")
	uri := (&url.URL{Scheme: "file", Path: path}).String()
	var tif bytes.Buffer
	if err := tiff.Encode(&tif, src, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind string
		data []byte
	}{
		{"public.file-url", []byte(uri)}, {"public.png", png}, {"public.jpeg", encodeJPEG(t, src)}, {"public.tiff", tif.Bytes()},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			fixturePath := filepath.Join(dir, "payload")
			if err := os.WriteFile(fixturePath, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			set(tc.kind, fixturePath)
			probe, err := readMacClipboardImage(t.Context(), nil, board)
			if err != nil || probe.key == "" || len(probe.data) > 0 {
				t.Fatalf("probe: %+v %v", probe, err)
			}
			if tc.kind == "public.file-url" {
				if probe.path != path {
					t.Fatalf("path = %q", probe.path)
				}
				if err := os.WriteFile(path, png, 0600); err != nil {
					t.Fatal(err)
				}
			}
			m := NewModel(Config{NoColor: true, NoAnimation: true})
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
			m.cfg.ReadClipboardText = func() (string, error) { t.Fatal("image fell through to text"); return "", nil }
			m.cfg.systemClipboardImages = func(ctx context.Context, notify func(string)) (clipboardImage, error) {
				return readMacClipboardImage(ctx, notify, board)
			}
			m.Update(m.probeClipboardImage()())
			if !strings.Contains(ansi.Strip(m.View().Content), "ctrl+v paste image") {
				t.Fatal("missing paste hint")
			}
			start := time.Now()
			_, cmd := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
			_, watch := m.Update(cmd())
			frame := ansi.Strip(m.View().Content)
			elapsed := time.Since(start)
			if len(m.inputAttachments) != 1 || m.clipboardImageKey != probe.key || strings.Contains(frame, "paste image") || !strings.Contains(frame, "[image #1]") {
				t.Fatalf("paste frame:\n%s", frame)
			}
			runTeaCmds(t, m, watch)
			t.Logf("named pasteboard: key to placeholder frame %v; ready %v", elapsed, time.Since(start))
			temp := m.inputAttachments[0].Name
			if temp == path {
				t.Fatal("attachment used user file")
			}
			cleanupPath(t, temp)
			cfg, format := decodeConfig(t, temp)
			if cfg.Width != 2048 || cfg.Height != 1024 || (format != "png" && format != "jpeg") {
				t.Fatalf("image %v %s", cfg, format)
			}
		})
	}
}

func macNamedPasteboardAvailable(t *testing.T, board string) bool {
	t.Helper()
	const probe = `
ObjC.import('AppKit')
function run(argv) {
    const board = $.NSPasteboard.pasteboardWithName(argv[0])
    return board != null && typeof board.setDataForType === 'function' ? 'yes' : 'no'
}
`
	out, err := exec.Command("osascript", "-l", "JavaScript", "-e", probe, board).CombinedOutput()
	return err == nil && strings.TrimSpace(string(out)) == "yes"
}
