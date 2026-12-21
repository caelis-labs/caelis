package tuiapp

// Drafts belong to this terminal's presentation, never to the Host's Session
// transcript. Reattaching rebuilds output from Control while preserving input.
type sessionDraft struct {
	text        string
	cursor      int
	attachments []inputAttachment
	pending     pendingPromptQueue
	children    map[string]sessionComposerDraft
}

type sessionComposerDraft struct {
	text        string
	attachments []inputAttachment
}

type sessionHistoryReadyMsg struct{}

func (m *Model) captureSessionDraft(clearCommand bool) sessionDraft {
	draft := sessionDraft{
		text: m.textarea.Value(), cursor: m.textareaCursorIndex(),
		attachments: cloneInputAttachments(m.inputAttachments),
		children:    make(map[string]sessionComposerDraft),
	}
	if clearCommand {
		draft.text, draft.cursor = "", 0
	}
	for id, child := range m.sessionDrafts[m.currentSessionID].children {
		draft.children[id] = child
	}
	for _, pending := range m.pendingQueue {
		if pending.dispatchScheduled() {
			pending.deferUntilIdle()
		}
		pending.attachments = cloneAttachments(pending.attachments)
		draft.pending = append(draft.pending, pending)
	}
	for callID, view := range m.subagentOutputViews {
		if view.pane == nil || !view.pane.editorReady {
			continue
		}
		child := sessionComposerDraft{
			text: view.pane.editor.Value(), attachments: cloneInputAttachments(view.pane.attachments),
		}
		if child.text == "" && len(child.attachments) == 0 {
			delete(draft.children, callID)
		} else {
			draft.children[callID] = child
		}
	}
	return draft
}

func (m *Model) saveSessionDraft() {
	draft := m.captureSessionDraft(false)
	if draft.empty() {
		delete(m.sessionDrafts, m.currentSessionID)
		return
	}
	if m.sessionDrafts == nil {
		m.sessionDrafts = make(map[string]sessionDraft)
	}
	m.sessionDrafts[m.currentSessionID] = draft
}

const (
	maxSessionDrafts     = 16
	maxSessionDraftBytes = 8 << 20
)

// Gate voluntary navigation before Control starts the switch. The commit
// still saves edits made while history loads, without evicting other drafts.
func (m *Model) canSaveSessionDraft(destination string, clearCommand bool) bool {
	draft := m.captureSessionDraft(clearCommand)
	if draft.empty() || (m.currentSessionID == "" && m.sessionDrafts[destination].empty()) {
		return true
	}
	count, size := 1, draft.bytes()
	for id, saved := range m.sessionDrafts {
		if id == m.currentSessionID {
			continue
		}
		if destination != "" && id == destination {
			// The selected Session's main composer and queue become active.
			// Unopened child editors keep their saved drafts.
			saved = sessionDraft{children: saved.children}
		}
		if !saved.empty() {
			count++
			size += saved.bytes()
		}
	}
	return count <= maxSessionDrafts && size <= maxSessionDraftBytes
}

func (d sessionDraft) empty() bool {
	return d.text == "" && len(d.attachments) == 0 && len(d.pending) == 0 && len(d.children) == 0
}

func (d sessionDraft) bytes() int {
	total := len(d.text) + pendingPromptQueueBytes(d.pending)
	for _, attachment := range d.attachments {
		total += len(attachment.Name) + len(attachment.Content) + 32
	}
	for _, child := range d.children {
		total += len(child.text)
		for _, attachment := range child.attachments {
			total += len(attachment.Name) + len(attachment.Content) + 32
		}
	}
	return total
}

func (m *Model) restoreSessionDraft() {
	draft := m.sessionDrafts[m.currentSessionID]
	if len(draft.children) == 0 {
		delete(m.sessionDrafts, m.currentSessionID)
	} else {
		m.sessionDrafts[m.currentSessionID] = sessionDraft{children: draft.children}
	}
	m.textarea.SetValue(draft.text)
	m.moveTextareaCursorToIndex(draft.cursor)
	m.inputAttachments = cloneInputAttachments(draft.attachments)
	m.syncAttachmentSummary()
	m.syncInputFromTextarea()
	m.pendingQueue = draft.pending
	m.historyIndex = -1
	m.historyDraft = ""
	m.historyDraftAttachments = nil
}

func (m *Model) restoreChildSessionDraft(pane *subagentOutputOverlayState) {
	draft, ok := m.sessionDrafts[m.currentSessionID].children[pane.callID]
	if !ok {
		return
	}
	pane.editor.SetValue(draft.text)
	pane.attachments = cloneInputAttachments(draft.attachments)
	children := m.sessionDrafts[m.currentSessionID].children
	delete(children, pane.callID)
	if len(children) == 0 {
		delete(m.sessionDrafts, m.currentSessionID)
	}
	for _, item := range pane.attachments {
		if job := item.preparation; job != nil {
			job.pane = pane
		}
	}
}
