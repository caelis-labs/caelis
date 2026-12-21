package tuiapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	tea "charm.land/bubbletea/v2"
)

// Copies of a token in a draft, history, or the pending queue share one
// acquisition. Only Update changes submitted. Closing done publishes path
// and err to all readers, including a send racing the completion message.
type imagePreparation struct {
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	path      string
	err       error
	submitted bool
	pane      *subagentOutputOverlayState
}

type preparedImageMsg struct{ job *imagePreparation }

// Return as soon as the reader identifies the image. Keep the same native
// read running even if Enter or another paste arrives before the bytes.
func (p *clipboardPaste) acquireImage(sender *ProgramSender, read clipboardImageReader) (string, *imagePreparation) {
	job := &imagePreparation{ctx: p.ctx, cancel: p.cancel, done: make(chan struct{}), pane: p.pane}
	first := make(chan string, 1)
	var once sync.Once
	var selection string
	announce := func(key string) {
		once.Do(func() {
			selection = key
			first <- key
		})
	}
	prepare := func() {
		defer close(job.done)
		src, err := read(p.ctx, announce)
		announce(src.key)
		if err != nil || src.key == "" || src.key != selection {
			job.err = errClipboardImageRead
			return
		}
		_, job.path, job.err = src.attach(p.ctx)
		if job.path != "" {
			keepClipboardImage(p.ctx, sender, job.path, job.err == nil)
		}
	}
	if sender == nil {
		go prepare()
	} else if !sender.startForwarder(prepare) {
		return "", nil
	}
	select {
	case key := <-first:
		if key != "" {
			return key, job
		}
	case <-p.ctx.Done():
	}
	return "", nil
}

func (j *imagePreparation) result() (string, error) {
	select {
	case <-j.ctx.Done():
		return "", context.Canceled
	case <-j.done:
	}
	if j.err != nil {
		return "", j.err
	}
	if j.path == "" || j.ctx.Err() != nil {
		return "", errClipboardImageRead
	}
	return j.path, nil
}

// Called on the UI thread before clearing the draft, including for prompts
// deferred until idle. An editor deletion no longer owns this work.
func submitImages(items []Attachment) {
	for _, item := range items {
		if job := item.preparation; job != nil {
			job.submitted = true
		}
	}
}

// Only called inside a command, on its private copy of the submission.
func bindImages(items []Attachment) error {
	for i := range items {
		if job := items[i].preparation; job != nil {
			path, err := job.result()
			if err != nil {
				return fmt.Errorf("not sent · replace image #%d and retry: %w", i+1, err)
			}
			items[i].Name = path
			items[i].preparation = nil
		}
	}
	return nil
}

func (m *Model) imageDraft(job *imagePreparation) []inputAttachment {
	if job.pane != nil {
		return job.pane.attachments
	}
	return m.inputAttachments
}

func (m *Model) checkImagePreparations() {
	m.preparing = slices.DeleteFunc(m.preparing, func(job *imagePreparation) bool {
		if job.submitted {
			return true
		}
		if m.quit || !m.hasImageDraft(job) {
			job.cancel()
			return true
		}
		return false
	})
}

func (m *Model) hasImageDraft(job *imagePreparation) bool {
	matches := func(item inputAttachment) bool { return item.preparation == job }
	if slices.ContainsFunc(m.imageDraft(job), matches) {
		return true
	}
	for _, draft := range m.sessionDrafts {
		if slices.ContainsFunc(draft.attachments, matches) {
			return true
		}
		for _, child := range draft.children {
			if slices.ContainsFunc(child.attachments, matches) {
				return true
			}
		}
	}
	return false
}

func (m *Model) finishImagePreparation(job *imagePreparation) tea.Cmd {
	m.preparing = slices.DeleteFunc(m.preparing, func(j *imagePreparation) bool { return j == job })
	items := m.imageDraft(job)
	for i, item := range items {
		if item.preparation != job {
			continue
		}
		path, err := job.result()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			if job.pane != nil {
				job.pane.inputStatus = "Paste failed: replace image · " + err.Error()
				return nil
			}
			return m.reportClipboardError("replace pasted image", err)
		}
		items[i].Name = path
		items[i].preparation = nil
		if job.pane == nil {
			m.syncBackendAttachments()
		}
	}
	return nil
}

// Escape removes only the newest unfinished token in this draft. The
// ordinary orphan reconciliation keeps other image identities and offsets.
func (m *Model) cancelDraftImage(pane *subagentOutputOverlayState) bool {
	for i := len(m.preparing) - 1; i >= 0; i-- {
		job := m.preparing[i]
		if job.pane != pane || job.submitted {
			continue
		}
		items := m.imageDraft(job)
		index := slices.IndexFunc(items, func(item inputAttachment) bool { return item.preparation == job })
		if index < 0 {
			continue
		}
		job.cancel()
		items = slices.Delete(items, index, index+1)
		if pane != nil {
			pane.attachments = items
			pane.reconcileEditorAttachments()
		} else {
			m.applyAttachmentValue(m.textarea.Value(), items)
			m.syncBackendAttachments()
			m.syncInputFromTextareaAndFollow()
		}
		return true
	}
	return false
}
