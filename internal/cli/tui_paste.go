package cli

import (
	"bytes"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	tuiapp "github.com/caelis-labs/caelis/surfaces/tui/app"
)

// Ultraviolet 39a299002c94 expires partial CSI sequences even during a
// paste and interprets controls in its body. Remove this adapter once its
// paste scanner handles opaque, bounded frames across arbitrary reads.
type pasteReader struct {
	input       io.Reader
	pending     []byte
	forwarded   int
	forwardedAt time.Time
	active      bool
	size        int
	discard     bool
}

// Keep the file methods used by Bubble Tea for raw mode and cancelable reads.
type pasteFile struct {
	*os.File
	reader *pasteReader
}

func (f *pasteFile) Read(p []byte) (int, error) { return f.reader.Read(p) }

func terminalPasteInput(in io.Reader) (io.Reader, func(tea.Model, tea.Msg) tea.Msg) {
	if in == nil {
		return nil, nil
	}
	r := &pasteReader{input: in}
	if f, ok := in.(*os.File); ok {
		// Leave Windows console records with the native console reader.
		if runtime.GOOS == "windows" {
			return f, nil
		}
		return &pasteFile{File: f, reader: r}, filterTerminalPaste
	}
	return r, filterTerminalPaste
}

// Limit the decoded input bytes. Ultraviolet retains up to twice this
// many ASCII bytes while waiting for the end marker.
const maxTerminalPaste = 8 << 20

func (r *pasteReader) Read(p []byte) (int, error) {
	// The outer cancel reader waits for fd readiness before every Read.
	// Never read twice or leave completed output waiting for another key.
	// The second half holds the raw input. Each byte expands to at most two.
	if len(p) == 0 {
		return 0, nil
	}
	data := p[(len(p)+1)/2:]
	if len(data) <= len(r.pending) {
		return 0, io.ErrShortBuffer
	}
	n, err := r.input.Read(data[len(r.pending):])
	if n == 0 {
		return 0, err
	}
	n += copy(data, r.pending)
	r.pending = nil
	return len(r.frame(p[:0], data[:n])), err
}

func (r *pasteReader) frame(out, data []byte) []byte {
	const start, end = ansi.BracketedPasteStart, ansi.BracketedPasteEnd
	for len(data) > 0 {
		if data[0] == ansi.ESC && len(data) < len(start) &&
			(bytes.HasPrefix([]byte(start), data) || r.active && bytes.HasPrefix([]byte(end), data)) {
			// A bare Esc or Alt+[ still belongs to the normal ESC timer.
			// Inside a paste, never expose a partial marker to that timer.
			if !r.active && len(data) <= 2 {
				out = append(out, data[r.forwarded:]...)
				r.forwarded = len(data)
				r.forwardedAt = time.Now()
			}
			r.pending = bytes.Clone(data)
			break
		}
		opening := bytes.HasPrefix(data, []byte(start))
		if r.forwarded > 0 {
			sent := r.forwarded
			r.forwarded = 0
			if !opening {
				data = data[sent:]
				continue
			}
			// Complete a still-pending Esc, but do not type its suffix if
			// it expired. Always send the full opener before payload, even
			// in a timer race. Ultraviolet ignores nested starts.
			if time.Since(r.forwardedAt) < uv.DefaultEscTimeout {
				out = append(out, start[sent:]...)
			}
		}
		if !r.active && opening {
			out = append(out, start...)
			data = data[len(start):]
			r.active = true
			continue
		}
		if r.active && bytes.HasPrefix(data, []byte(end)) {
			out = append(out, end...)
			data = data[len(end):]
			r.active, r.discard, r.size = false, false, 0
			continue
		}
		if !r.active {
			out = append(out, data[0])
		} else if !r.discard {
			// A second paste before the end explicitly cancels both. Even
			// after Ctrl+C or overflow, drain through a real end delimiter.
			if r.size == maxTerminalPaste || data[0] == '\x03' || opening {
				out = append(out, '!') // non-hex cancellation marker
				r.discard = true
			} else {
				// Keep bytes opaque through Bubble Tea's ordinary paste event
				// path, including split UTF-8 and lookalikes such as CSI 201;2~.
				out = hex.AppendEncode(out, data[:1])
				r.size++
			}
		}
		data = data[1:]
	}
	return out
}

func filterTerminalPaste(_ tea.Model, msg tea.Msg) tea.Msg {
	paste, ok := msg.(tea.PasteMsg)
	if !ok {
		return msg
	}
	data, err := hex.DecodeString(paste.Content)
	if err != nil {
		return tuiapp.SetHintMsg{Hint: "Paste discarded (interrupted or over 8 MiB). Paste again.", Priority: tuiapp.HintPriorityHigh}
	}
	return tea.PasteMsg{Content: string(data)}
}
