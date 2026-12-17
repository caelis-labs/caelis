package tuiapp

import (
	"context"
	"time"

	"charm.land/bubbles/v2/list"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// OverlayState groups all overlay-related state: BTW drawer, prompt modal,
// slash completion, palette, file mentions, resume picker, and
// slash-arg overlays. It is embedded in Model so that field access
// (e.g. m.btwOverlay) continues to work unchanged.
//
// Overlays MUST NOT directly modify Document blocks. They render above or
// below the viewport as temporary UI and communicate results via Submission
// or callback messages.
type OverlayState struct {
	experimental *experimentalState
	btwOverlay   *btwOverlayState
	btwDismissed bool

	launchWorkspace    session.WorkspaceRef
	sessionPinPending  bool
	sessionPicker      *sessionPickerState
	sessionPickerSeq   uint64
	wizardOverlay      *wizardOverlayState
	subagentOverlay    *subagentOverlayState
	subagentRequestSeq uint64

	subagentOutputOverlay *subagentOutputOverlayState
	subagentRosterPressed bool

	activePrompt  *promptState
	pendingPrompt []PromptRequestMsg

	showPalette      bool
	palette          list.Model
	paletteAnimLines int
	paletteAnimating bool

	mentionQuery          string
	mentionPrefix         string
	mentionCandidates     []CompletionCandidate
	mentionIndex          int
	mentionStart          int
	mentionEnd            int
	mentionLimit          int
	mentionRequestSeq     uint64
	mentionRequestQuery   string
	mentionRequestPrefix  string
	mentionRequestLimit   int
	mentionRequestPending bool
	mentionRequestCancel  context.CancelFunc

	slashCandidates       []string
	slashDisplays         map[string]string
	slashDetails          map[string]string
	slashGroups           []slashCompletionGroup
	slashIndex            int
	slashPrefix           string
	slashSkillOnly        bool
	slashStart            int
	slashEnd              int
	slashSkillCatalog     []CompletionCandidate
	slashSkillLoaded      bool
	slashSkillLoadPending bool
	slashSkillLoadSeq     uint64

	slashArgActive            bool
	slashArgCommand           string
	slashArgQuery             string
	slashArgCandidates        []SlashArgCandidate
	slashArgIndex             int
	modelPicker               *modelPickerState
	slashArgLoadSeq           uint64
	slashArgLoadPending       bool
	slashArgLoadCommand       string
	slashArgLoadLabel         string
	slashArgLoadStartedAt     time.Time
	slashArgLoadAuthURL       string
	slashArgLoadAuthCode      string
	slashArgLoadAuthPrompt    chan PromptResponse
	slashArgLoadCancel        context.CancelFunc
	slashArgLoaded            bool
	slashArgLoadedCommand     string
	slashArgLoadedCandidates  []SlashArgCandidate
	slashArgCandidateCommand  string
	slashArgCompletionSettled bool
	slashArgRequestSeq        uint64
	slashArgRequestCommand    string
	slashArgRequestQuery      string
	slashArgRequestPending    bool
	slashArgRequestCancel     context.CancelFunc

	completionWindow completionWindowState
	completionMouse  completionMouseState

	completionRefreshSeq uint64
}

// HasActiveOverlay returns true if any overlay is currently visible.
func (o *OverlayState) HasActiveOverlay() bool {
	return o.experimental != nil || o.wizardOverlay != nil || o.btwOverlay != nil ||
		o.subagentOverlay != nil ||
		o.subagentOutputOverlay != nil ||
		o.activePrompt != nil ||
		o.showPalette ||
		len(o.mentionCandidates) > 0 ||
		len(o.slashCandidates) > 0 ||
		o.sessionPicker != nil ||
		o.slashArgActive
}
