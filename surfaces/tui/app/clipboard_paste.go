package tuiapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

// A request belongs to one draft. Edits and caret moves keep that identity.
// Replacing the draft invalidates it even if the replacement text is identical.
type clipboardPaste struct {
	next      *clipboardPaste
	result    *clipboardPasteResult
	send      bool
	sessionID string
	pane      *subagentOutputOverlayState
	ctx       context.Context
	cancel    context.CancelFunc
}

type clipboardPasteResult struct {
	job     *imagePreparation
	request *clipboardPaste
	key     string
	text    string
	names   []string
	err     error
}

func (m *Model) cancelClipboardPaste() {
	for m.paste != nil {
		p := m.paste
		m.paste = p.next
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
	if msg.Key().IsRepeat || (m.paste != nil && (m.cfg.systemClipboardImages == nil || m.paste.send)) || m.sessionSwitchPending || m.quit {
		return nil
	}
	if m.cancelClipboardProbe != nil {
		m.cancelClipboardProbe()
		m.cancelClipboardProbe = nil
	}
	sender := m.cfg.ProgramSender
	ctx, cancel := context.WithCancel(sender.observationContext(m.cfg.Context))
	p := &clipboardPaste{sessionID: m.currentSessionID, pane: pane, ctx: ctx, cancel: cancel}
	// Acquire each explicit selection immediately. Commit recognitions in
	// key order even if two helper processes announce them in reverse.
	tail := &m.paste
	for *tail != nil {
		tail = &(*tail).next
	}
	*tail = p
	imageFirst := key.Matches(msg, m.keys.ImagePaste)
	fallback := !imageFirst && m.shouldFallbackTextPasteToImage(msg)
	readText, readImage := m.cfg.ReadClipboardText, m.cfg.PasteClipboardImage
	if readText == nil {
		readText = func() (string, error) { return defaultReadClipboardText(ctx) }
	}
	system := m.cfg.systemClipboardImages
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
		var path string
		switch {
		case readImage != nil:
			r.key = "image"
			r.names, path, r.err = readImage()
		case system != nil:
			r.key, r.job = p.acquireImage(sender, system)
			if r.job != nil {
				// Reserve a normal image token. Only binding supplies its path.
				r.names = []string{""}
				r.err = nil
			}
		}
		if path != "" {
			keepClipboardImage(ctx, sender, path, r.err == nil && slices.Contains(r.names, path))
		}
		if len(r.names) > 0 || (r.err != nil && r.key != "") {
			r.text = ""
			return r
		}
		if imageFirst && ctx.Err() == nil {
			r.text, r.err = readText()
		}
		if (system != nil || readImage != nil) && r.text == "" {
			r.err = errors.New("copy one image or text and try again")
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
	if r.request.ctx.Err() != nil || m.paste == nil {
		return nil
	}
	r.request.result = &r
	var cmds []tea.Cmd
	for m.paste != nil && m.paste.result != nil {
		p := m.paste
		m.paste = p.next
		if m.paste != nil {
			m.paste.send = p.send && p.result.err == nil
			p.send = false
		}
		cmds = append(cmds, m.applyClipboardPaste(*p.result))
		p.result = nil
	}
	return tea.Batch(cmds...)
}

func (m *Model) applyClipboardPaste(r clipboardPasteResult) tea.Cmd {
	p := r.request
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
	if len(r.names) > 0 {
		m.clipboardImageKey = r.key
		m.clipboardHintUntil = time.Time{}
	}
	if p.pane != nil {
		if strings.HasPrefix(p.pane.inputStatus, "Paste failed: ") {
			p.pane.inputStatus = ""
		}
		p.pane.insertClipboardPaste(r)
	} else if len(r.names) > 0 {
		m.insertClipboardAttachments(r.names, r.job)
		m.dismissVisibleHint()
	} else {
		m.insertComposerTextOrCollapse(r.text)
	}
	if r.job != nil {
		m.preparing = append(m.preparing, r.job)
		watch := func() tea.Msg {
			select {
			case <-r.job.done:
			case <-r.job.ctx.Done():
			}
			return preparedImageMsg{r.job}
		}
		if p.send {
			if p.pane != nil {
				return tea.Batch(watch, m.submitPanePrompt())
			}
			_, cmd := m.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			return tea.Batch(watch, cmd)
		}
		return watch
	}
	return nil
}
