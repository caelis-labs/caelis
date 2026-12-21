package tuiapp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver"
)

func TestSessionDraftNavigationExchangesSavedDestination(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true, ExecuteLine: func(Submission) TaskResultMsg { return TaskResultMsg{} }})
	m.currentSessionID = "source"
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.sessionDrafts = make(map[string]sessionDraft)
	for i := range maxSessionDrafts - 1 {
		m.sessionDrafts[fmt.Sprintf("saved-%d", i)] = sessionDraft{text: "untouched"}
	}
	m.sessionDrafts["destination"] = sessionDraft{
		text: "destination draft", cursor: 5,
		pending:  pendingPromptQueue{{operationID: "destination-op", execLine: "destination queue", state: pendingPromptAccepted}},
		children: map[string]sessionComposerDraft{"hidden": {text: "child draft"}},
	}
	m.restoreHistoryEntry("source draft", []inputAttachment{{Kind: attachmentKindImage, Name: "source.png", Offset: 3}})
	m.pendingQueue = pendingPromptQueue{{operationID: "source-op", execLine: "source queue", state: pendingPromptQueued}}
	before := m.textarea.Value()
	m.executeLineCmd(Submission{Text: "/resume destination"})
	if m.sessionSwitchPending || !strings.Contains(m.hint, "Session draft limit reached") || m.textarea.Value() != before {
		t.Fatalf("blocked navigation changed source draft: pending=%v hint=%q text=%q", m.sessionSwitchPending, m.hint, m.textarea.Value())
	}
	if !strings.Contains(m.sessionDrafts["destination"].children["hidden"].text, "child draft") || len(m.sessionDrafts) != maxSessionDrafts {
		t.Fatal("blocked navigation evicted a saved draft")
	}
	// With one free slot the hidden child continues to occupy its saved slot.
	delete(m.sessionDrafts, "saved-0")
	if m.executeLineCmd(Submission{Text: "/resume destination"}) == nil || !m.sessionSwitchPending {
		t.Fatal("navigation with a free slot did not start")
	}
	m.Update(sessionViewStartMsg{generation: 1, state: appserver.SessionState{SessionID: "destination"}})
	m.Update(sessionHistoryReadyMsg{})
	if m.textarea.Value() != "destination draft" || m.textareaCursorIndex() != 5 || m.pendingQueue[0].operationID != "destination-op" {
		t.Fatal("destination composer and pending input were not mounted")
	}
	if m.sessionDrafts["destination"].children["hidden"].text != "child draft" || m.sessionDrafts["destination"].text != "" || len(m.sessionDrafts["destination"].pending) != 0 {
		t.Fatal("destination did not retain only the hidden child draft")
	}
	// Restoring the child consumes its saved slot. The source can now trade
	// places with the active draft without allocating an extra saved slot.
	pane := &subagentOutputOverlayState{callID: "hidden"}
	m.ensureSubagentEditor(pane)
	m.restoreChildSessionDraft(pane)
	if pane.editor.Value() != "child draft" {
		t.Fatal("lazy child restore lost its draft")
	}
	m.sessionDrafts["saved-0"] = sessionDraft{text: "untouched"}
	if m.executeLineCmd(Submission{Text: "/resume source"}) == nil || !m.sessionSwitchPending {
		t.Fatal("navigation did not credit the saved destination slot")
	}
	m.Update(sessionViewStartMsg{generation: 2, state: appserver.SessionState{SessionID: "source"}})
	m.Update(sessionHistoryReadyMsg{})
	if m.textarea.Value() != before || len(m.inputAttachments) != 1 || m.inputAttachments[0].Name != "source.png" || m.pendingQueue[0].operationID != "source-op" {
		t.Fatal("return navigation lost source composer, image, or queued prompt")
	}
}

func TestSessionDraftPreservesFullEditorAndSkipsEmpty(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true})
	m.currentSessionID = "source"
	m.saveSessionDraft()
	if len(m.sessionDrafts) != 0 {
		t.Fatal("empty composer occupies a saved slot")
	}
	text := strings.Repeat(strings.Repeat("长草稿", 30)+"\n", 4_000)
	m.textarea.SetValue(text)
	m.applySessionReconnectState(appserver.SessionState{SessionID: "another"})
	m.applySessionReconnectState(appserver.SessionState{SessionID: "source"})
	if m.textarea.Value() != text {
		t.Fatalf("restored draft has %d bytes, want all %d", len(m.textarea.Value()), len(text))
	}
}

func TestSessionDraftKeepsPreparingImageAcrossNavigation(t *testing.T) {
	m := NewModel(Config{NoColor: true, NoAnimation: true})
	m.currentSessionID = "source"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job := &imagePreparation{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	m.restoreHistoryEntry("inspect", []inputAttachment{{Kind: attachmentKindImage, Name: "image", Offset: 7, preparation: job}})
	m.preparing = append(m.preparing, job)
	m.applySessionReconnectState(appserver.SessionState{SessionID: "another"})
	m.checkImagePreparations()
	if ctx.Err() != nil {
		t.Fatal("Session switch canceled the saved image draft")
	}
	m.applySessionReconnectState(appserver.SessionState{SessionID: "source"})
	job.path = "image.png"
	close(job.done)
	m.finishImagePreparation(job)
	text, _, files := m.prepareComposerSubmission()
	if text != "inspect" || len(files) != 1 || files[0].Name != "image.png" {
		t.Fatal("restored draft could not use the prepared image")
	}
}
