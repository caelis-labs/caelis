package tuiapp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

const clipboardPasteHint = "Pasting… · Esc to cancel"

// A request belongs to one draft. Edits and caret moves keep that identity.
// Replacing the draft invalidates it even if the replacement text is identical.
type clipboardPaste struct {
	sessionID string
	pane      *subagentOutputOverlayState
	ctx       context.Context
	cancel    context.CancelFunc
}

type clipboardPasteResult struct {
	request *clipboardPaste
	text    string
	names   []string
	err     error
}

func (m *Model) cancelClipboardPaste() {
	if p := m.paste; p != nil {
		m.paste = nil
		p.cancel()
	}
}

func (m *Model) checkClipboardTarget() {
	p := m.paste
	if p == nil {
		return
	}
	var pane *subagentOutputOverlayState
	if m.workspace.childFocused || (m.subagentOutputOverlay != nil && !m.workspaceLayout().split) {
		pane = m.subagentOutputOverlay
	}
	if m.quit || m.sessionSwitchPending || p.ctx.Err() != nil || p.sessionID != m.currentSessionID || p.pane != pane {
		m.cancelClipboardPaste()
	}
}

func (m *Model) startClipboardPaste(msg tea.KeyMsg, pane *subagentOutputOverlayState) tea.Cmd {
	if msg.Key().IsRepeat || m.paste != nil || m.sessionSwitchPending || m.quit {
		return nil
	}
	if m.cancelClipboardProbe != nil {
		m.cancelClipboardProbe()
	}
	sender := m.cfg.ProgramSender
	ctx, cancel := context.WithCancel(sender.observationContext(m.cfg.Context))
	p := &clipboardPaste{sessionID: m.currentSessionID, pane: pane, ctx: ctx, cancel: cancel}
	m.paste = p
	imageFirst := key.Matches(msg, m.keys.ImagePaste)
	fallback := !imageFirst && m.shouldFallbackTextPasteToImage(msg)
	readText, readImage := m.cfg.ReadClipboardText, m.cfg.PasteClipboardImage
	if readText == nil {
		readText = func() (string, error) { return defaultReadClipboardText(ctx) }
	}
	if readImage == nil && m.cfg.systemClipboardImages {
		readImage = func() ([]string, string, error) { return defaultPasteClipboardImage(ctx) }
	}
	return func() tea.Msg {
		r := clipboardPasteResult{request: p}
		if sender != nil {
			if !sender.beginForwarder() {
				return r
			}
			defer sender.forwarders.Done()
		}
		if ctx.Err() != nil {
			return r
		}
		if !imageFirst {
			r.text, r.err = readText()
			if !fallback || (r.err == nil && r.text != "") || ctx.Err() != nil {
				return r
			}
		}
		if readImage != nil {
			names, path, err := readImage()
			if path != "" {
				keepClipboardImage(ctx, sender, path, err == nil && slices.Contains(names, path))
			}
			if len(names) > 0 || err != nil {
				r.names, r.err, r.text = names, err, ""
				return r
			}
		}
		if imageFirst && ctx.Err() == nil {
			r.text, r.err = readText()
		}
		return r
	}
}

// The reader's second return value is its temporary output. Other names
// can refer to user files. A discarded result must also be cleaned up when
// Bubble Tea exits without delivering it. Successful files back local history
// until the program context closes.
func keepClipboardImage(ctx context.Context, sender *ProgramSender, path string, accepted bool) {
	if !isClipboardGeneratedImagePath(path) || filepath.Dir(path) != filepath.Join(os.TempDir(), clipboardImageTempDirName) {
		return
	}
	if !accepted || ctx.Err() != nil {
		_ = os.Remove(path)
		return
	}
	tracked := sender.beginForwarder()
	if sender != nil && !tracked {
		_ = os.Remove(path)
		return
	}
	context.AfterFunc(ctx, func() {
		if tracked {
			defer sender.forwarders.Done()
		}
		_ = os.Remove(path)
	})
}

func (m *Model) finishClipboardPaste(r clipboardPasteResult) tea.Cmd {
	p := r.request
	if p != m.paste {
		return nil
	}
	m.paste = nil
	if p.ctx.Err() != nil {
		return nil
	}
	if r.err != nil || len(r.names) == 0 {
		p.cancel()
	}
	if r.err != nil {
		if p.pane != nil {
			p.pane.inputStatus = "Paste failed: " + r.err.Error()
			return nil
		}
		return m.reportClipboardError("paste", r.err)
	}
	if p.pane != nil {
		if strings.HasPrefix(p.pane.inputStatus, "Paste failed: ") {
			p.pane.inputStatus = ""
		}
		p.pane.insertClipboardPaste(r)
	} else if len(r.names) > 0 {
		m.insertAttachmentsAtCursor(r.names)
		m.dismissVisibleHint()
	} else {
		m.insertComposerTextOrCollapse(r.text)
	}
	return nil
}
