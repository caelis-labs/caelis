package tuiapp

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/surfaces/internal/transcript"
)

const subagentOutputRenderInterval = 50 * time.Millisecond

type subagentOutputRenderTickMsg struct {
	callID string
}

// subagentOutputView is a transient, presentation-only projection of one
// anchored child Task. Its block reuses the Side ACP renderer but is not part
// of the main Document and never becomes Session or Task authority. Views and
// their bounded child display window can be evicted independently of the Task.
type subagentOutputNarrativeKey struct {
	block     *ParticipantTurnBlock
	kind      TranscriptNarrativeKind
	messageID string
}

type childProjectionKey struct {
	id   string
	kind transcript.EventKind
}

type subagentOutputView struct {
	streamRecovering bool
	streamStop       childStreamStop
	retentionUpdates int
	retentionBlocks  int
	lastViewed       time.Time
	historyBefore    string
	history          *subagentOutputView
	pane             *subagentOutputOverlayState
	activity         runningHintTracker
	callID           string
	scopeID          string // Observed child scope; presentation routing only.
	taskHandle       string
	participantID    string
	actor            string
	title            string
	document         *Document
	turnBlocks       map[string]*ParticipantTurnBlock
	turnID           string
	// block is the current transcript block. Historical blocks remain in
	// document and are rendered in stream order; TurnID is internal routing
	// metadata, never overlay identity or lifecycle authority.
	block           *ParticipantTurnBlock
	revision        uint64
	renderReady     bool
	renderScheduled bool
	historyResolved bool
	partialHistory  bool
	// directoryActivityID is the latest Control-owned child activity identity.
	// Transcript Turn IDs do not own Task lifecycle.
	directoryActivityID string
	// liveActivityID is the latest Control-owned activity observed by this
	// Surface's attached content follower.
	liveActivityID  string
	renderCache     subagentOutputRenderCache
	seenProjections map[childProjectionKey]struct{}
	approvalReviews childApprovalReviews
	// liveNarratives records typed messages that entered this detached view as
	// live deltas. A later final snapshot with the same message identity replaces
	// that stream; compatibility frames that arrive final-only remain deltas.
	liveNarratives map[subagentOutputNarrativeKey]struct{}
}

type subagentOutputRenderCache struct {
	entries   []subagentOutputRenderEntry
	revision  uint64
	width     int
	height    int
	termWidth int
	themeKey  string
	workspace string
	rows      []RenderedRow
	fixedRows []string
	// paintedRows lazily caches the physical background pass for stable rows.
	// Live revisions reuse the unchanged prefix instead of reparsing every
	// visible ANSI row on every 50 ms render tick.
	paintedRows       []string
	paintedSurfaceKey string
	renders           uint64
}

func (m *Model) observeSubagentOutputEvents(events []TranscriptEvent) bool {
	if m == nil {
		return false
	}
	changed := false
	for _, event := range events {
		if m.cfg.TaskStreams != nil && event.Scope == ACPProjectionSubagent &&
			event.DeliveryMode == eventstream.DeliveryCanonical && event.AnchorToolCallID == "" &&
			event.Kind == TranscriptEventNarrative &&
			(event.NarrativeKind == TranscriptNarrativeUser || event.NarrativeKind == TranscriptNarrativeAssistant) {
			// The parent Session retains sidecar dialogue as a canonical summary.
			// The Task stream owns the child pane's complete narrative, including
			// history and reconnect. Projecting both creates a second Turn.
			continue
		}
		// An external MCP call uses a different ID from the native StartThread
		// it invokes. The native call alone owns the directory relation.
		if event.Scope == ACPProjectionMain && event.Kind == TranscriptEventTool &&
			event.ToolName == surfaceToolSpawn && collaborationMCPTool(event.Meta) != surfaceToolSpawn {
			m.observeSubagentOutputOwner(event)
			changed = true
			continue
		}
		callID := m.subagentOutputEventKey(event)
		if callID == "" {
			continue
		}
		view := m.ensureSubagentOutputView(callID)
		if view == nil {
			continue
		}
		before := view.revision
		view.observeChildEvent(event)
		changed = changed || view.revision != before
	}
	if changed && len(m.subagentOutputViews) > childDisplayViews {
		selected := ""
		if m.subagentOutputOverlay != nil {
			selected = m.subagentOutputOverlay.callID
		}
		m.retainChildDisplayViews(selected)
	}
	return changed
}

func (m *Model) subagentOutputEventKey(event TranscriptEvent) string {
	if event.Scope == ACPProjectionSubagent && event.AnchorToolName == "js_exec" {
		// An inner invocation keeps its direct parent. Resolve only an already
		// observed parent within this child Turn; never bind by time or tool name.
		for key, view := range m.subagentOutputViews {
			if view == nil || view.scopeID != event.ScopeID {
				continue
			}
			for turn, block := range view.turnBlocks {
				if turn != event.TurnID {
					continue
				}
				for _, tool := range block.Events {
					if tool.Kind == SEToolCall && tool.CallID == event.AnchorToolCallID && isScriptToolEvent(tool) {
						return key
					}
				}
			}
		}
		if call := m.taskStreamCallIDsByID[event.ScopeID]; call != "" {
			return call
		}
		if event.ScopeID != "" {
			return "task:" + event.ScopeID
		}
		return ""
	}

	if eventTargetsSubagentOutputView(event) {
		return strings.TrimSpace(event.AnchorToolCallID)
	}
	if event.Scope == ACPProjectionSubagent && event.AnchorToolCallID == "" && strings.TrimSpace(event.ScopeID) != "" {
		// Typed scope owns the content even before directory discovery, including
		// cold Session replay. Directory metadata supplies labels, not routing.
		return "task:" + strings.TrimSpace(event.ScopeID)
	}
	return ""
}

func (m *Model) observeSubagentOutputOwner(event TranscriptEvent) {
	view := m.ensureSubagentOutputView(event.ToolCallID)
	if view == nil {
		return
	}
	// The empty block is only a presentation shell until child output arrives.
	// Preserve the Spawn observation time so a durable Task descriptor from the
	// same historical Session can supersede it during reconnect. Leaving the
	// constructor's time.Now here makes every replayed completed Task look older
	// than a freshly-created "running" view.
	if view.block != nil && view.turnID == "" && len(view.block.Events) == 0 &&
		!event.OccurredAt.IsZero() &&
		(view.block.StartedAt.IsZero() || event.OccurredAt.Before(view.block.StartedAt)) {
		view.block.StartedAt = event.OccurredAt
	}
	if handle := strings.TrimSpace(event.ToolTaskHandle); handle != "" {
		view.taskHandle = handle
	}
	if title := sanitizeSpawnHeaderArgs(event.ToolArgs); title != "" {
		view.title = title
	}
	if actor := subagentOutputActor("", view.title, view.taskHandle); actor != "" {
		view.actor = actor
		view.block.Actor = participantActorDisplayName(actor)
	}
	view.touch(true)
}

func (m *Model) ensureSubagentOutputView(callID string) *subagentOutputView {
	if m == nil {
		return nil
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}
	if m.subagentOutputViews == nil {
		m.subagentOutputViews = map[string]*subagentOutputView{}
	}
	if existing := m.subagentOutputViews[callID]; existing != nil {
		return existing
	}
	block := NewParticipantTurnBlock(callID, "")
	block.ChildPane = true
	document := NewDocument()
	document.Append(block)
	view := &subagentOutputView{
		callID:      callID,
		document:    document,
		turnBlocks:  map[string]*ParticipantTurnBlock{},
		block:       block,
		renderReady: true,
	}
	m.subagentOutputViews[callID] = view
	return view
}

// resetForReplacement drops only the transient child projection before an
// atomic fallback replacement. Stable Spawn/Task ownership stays mounted while
// the replacement rebuilds the visible child timeline.
func (v *subagentOutputView) resetForReplacement() {
	if v == nil {
		return
	}
	block := NewParticipantTurnBlock(v.callID, v.actor)
	block.ChildPane = true
	block.ParticipantID = v.taskHandle
	document := NewDocument()
	document.Append(block)
	v.document = document
	v.turnBlocks = map[string]*ParticipantTurnBlock{}
	v.turnID = ""
	v.activity.resetSession()
	v.block = block
	v.historyResolved = false
	v.partialHistory = false
	v.seenProjections = nil
	v.approvalReviews = v.approvalReviews.clone()
	v.liveNarratives = nil
	v.renderCache = subagentOutputRenderCache{}
	v.touch(true)
}

func (v *subagentOutputView) observeChildEvent(event TranscriptEvent) {
	if v == nil {
		return
	}
	if v.scopeID == "" && event.Scope == ACPProjectionSubagent {
		v.scopeID = event.ScopeID
	}

	defer v.retainDisplayWindow()
	if event.Kind == TranscriptEventAgentCommunication {
		incoming := agentCommunicationSubagentEvent(event)
		if _, patched := patchDocumentAgentCommunication(v.document, incoming); patched {
			v.touch(false)
			return
		}
		if !event.Replacement && documentContainsAgentCommunication(v.document, incoming) {
			return
		}
	}
	if projectionID := strings.TrimSpace(event.SourceProjectionID); projectionID != "" {
		// An attempt reset and its retry notice have the same source projection.
		key := childProjectionKey{id: projectionID, kind: event.Kind}
		if _, seen := v.seenProjections[key]; seen {
			return
		}
		if v.seenProjections == nil {
			v.seenProjections = make(map[childProjectionKey]struct{})
		}
		v.seenProjections[key] = struct{}{}
	}
	if event.Kind == TranscriptEventNarrative && event.NarrativeKind == TranscriptNarrativeUser {
		v.appendInput(event)
		v.touch(false)
		return
	}
	var block *ParticipantTurnBlock
	if event.Kind == TranscriptEventApproval {
		v.approvalReviews.remember(event)
		block = v.blockForObservedChildTool(event.ToolCallID)
	} else {
		block = v.blockForEvent(event)
	}
	if block == nil {
		return
	}
	if block == v.block {
		// Task events are observations relative to the parent, but describe
		// this pane's own activity. Older child Turns cannot change its hint.
		if v.activity.turnStartedAt.IsZero() {
			v.activity.beginTurn(block.StartedAt)
		}
		applyTranscriptActivity(&v.activity, event, func(TranscriptEvent) runningActivityTarget { return runningTargetTask })
	}
	actor := strings.TrimSpace(v.actor)
	if actor == "" && event.Kind != TranscriptEventAgentCommunication {
		actor = subagentOutputActor(event.Actor, v.title, v.taskHandle)
		if actor != "" {
			v.actor = actor
		}
	}
	result := applyTranscriptEventToParticipantTurn(block, event, participantTurnTranscriptPolicy{
		actor:                actor,
		appendFinalNarrative: v.shouldAppendFinalNarrative(block, event),
		hideTaskControl:      true,
		monotonicStatus:      true,
		reopenPlan:           true,
	})
	if event.Kind == TranscriptEventTool && v.applyChildReview(block, event.ToolCallID) {
		result.changed = true
	}
	if !result.changed {
		return
	}
	if result.terminal {
		if block == v.block {
			v.activity.endTurn()
		}
		finalizeSubagentOutputNarratives(block)
	}
	v.touch(false)
}

func (v *subagentOutputView) shouldAppendFinalNarrative(block *ParticipantTurnBlock, event TranscriptEvent) bool {
	if v == nil || block == nil || event.Kind != TranscriptEventNarrative ||
		(event.NarrativeKind != TranscriptNarrativeAssistant && event.NarrativeKind != TranscriptNarrativeReasoning) {
		return true
	}
	messageID := event.MessageID
	if messageID == "" {
		return true
	}
	key := subagentOutputNarrativeKey{block: block, kind: event.NarrativeKind, messageID: messageID}
	if !event.Final {
		if v.liveNarratives == nil {
			v.liveNarratives = make(map[subagentOutputNarrativeKey]struct{})
		}
		v.liveNarratives[key] = struct{}{}
		return true
	}
	_, streamed := v.liveNarratives[key]
	return !streamed
}

func (v *subagentOutputView) blockForObservedChildTool(callID string) *ParticipantTurnBlock {
	if v == nil || v.document == nil {
		return nil
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}
	blocks := v.document.Blocks()
	for i := len(blocks) - 1; i >= 0; i-- {
		block, ok := blocks[i].(*ParticipantTurnBlock)
		if ok && latestToolEventIndexForCallID(block.Events, callID) >= 0 {
			return block
		}
	}
	// Parent-feed reviews can precede the independent child history. Their
	// parent TurnID never creates a child block; the bounded review cache joins
	// them when the typed child tool anchor arrives.
	return nil
}

func (v *subagentOutputView) blockForEvent(event TranscriptEvent) *ParticipantTurnBlock {
	if v == nil {
		return nil
	}
	turnID := strings.TrimSpace(event.TurnID)
	if turnID == "" {
		return v.block
	}
	if block := v.turnBlocks[turnID]; block != nil {
		return block
	}
	if v.document == nil {
		v.document = NewDocument()
	}
	if v.turnBlocks == nil {
		v.turnBlocks = map[string]*ParticipantTurnBlock{}
	}
	block := v.block
	if v.turnID != "" || block == nil || len(block.Events) > 0 {
		block = NewParticipantTurnBlock(turnID, v.actor)
		block.ChildPane = true
		v.document.Append(block)
	}
	block.SessionID = turnID
	block.ParticipantID = v.taskHandle
	block.Actor = participantActorDisplayName(v.actor)
	if v.document.Find(block.BlockID()) == nil {
		v.document.Append(block)
	}
	if !event.OccurredAt.IsZero() {
		block.StartedAt = event.OccurredAt
	}
	v.turnBlocks[turnID] = block
	v.block = block
	v.turnID = turnID
	v.activity.beginTurn(block.StartedAt)
	return block
}

func (v *subagentOutputView) appendInput(event TranscriptEvent) {
	if v == nil {
		return
	}
	text := strings.TrimSpace(transcriptNarrativeText(event))
	if text == "" && !event.Replacement {
		return
	}
	block := v.blockForEvent(event)
	if block == nil {
		return
	}
	if event.MessageID != "" {
		for i := range block.Events {
			if block.Events[i].Kind == SEUserInput && block.Events[i].MessageID == event.MessageID {
				if event.Replacement {
					block.Events[i].Text = text
				} else {
					block.Events[i].Text += transcriptNarrativeText(event)
				}
				return
			}
		}
	}
	// Input is a visible narrative boundary, not a new child Turn. Keep tool
	// identity and lifecycle on the existing block while placing subsequent
	// output after the user row in the same ordered event sequence.
	closeLatestReasoningTiming(block.Events, event.OccurredAt)
	block.advanceNarrativeBoundary()
	block.Events = append(block.Events, SubagentEvent{
		Kind: SEUserInput, Text: text, StartedAt: event.OccurredAt,
		SourceEventID: event.SourceEventID, SourceProjectionID: event.SourceProjectionID,
		MessageID: event.MessageID,
	})
}

func (v *subagentOutputView) touch(immediate bool) {
	if v == nil {
		return
	}
	v.revision++
	if immediate {
		v.renderReady = true
	}
}

func (v *subagentOutputView) prepareVisibleRender() {
	if v == nil {
		return
	}
	v.renderReady = true
	v.renderScheduled = false
}

func (m *Model) requestSubagentOutputRender() tea.Cmd {
	if m == nil || m.subagentOutputOverlay == nil {
		return nil
	}
	view := m.subagentOutputViews[m.subagentOutputOverlay.callID]
	if view == nil || view.renderScheduled {
		return nil
	}
	view.renderScheduled = true
	callID := view.callID
	return tea.Tick(subagentOutputRenderInterval, func(time.Time) tea.Msg {
		return subagentOutputRenderTickMsg{callID: callID}
	})
}

func (m *Model) handleSubagentOutputRenderTick(msg subagentOutputRenderTickMsg) (tea.Model, tea.Cmd) {
	if m == nil {
		return m, nil
	}
	view := m.subagentOutputViews[strings.TrimSpace(msg.callID)]
	if view == nil {
		return m, nil
	}
	view.renderScheduled = false
	if m.subagentOutputOverlay == nil || m.subagentOutputOverlay.callID != view.callID {
		return m, nil
	}
	view.renderReady = true
	return m, nil
}

func finalizeSubagentOutputNarratives(block *ParticipantTurnBlock) {
	if block == nil {
		return
	}
	for index := range block.Events {
		event := &block.Events[index]
		if event.Kind != SEAssistant && event.Kind != SEReasoning {
			continue
		}
		if event.ActiveBuffer != nil {
			event.ActiveBuffer.Seal()
		}
	}
}

func subagentOutputActor(actor, title, handle string) string {
	if actor = strings.TrimSpace(actor); actor != "" {
		return actor
	}
	title = strings.TrimSpace(title)
	if candidate, _, ok := strings.Cut(title, ":"); ok {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && !strings.ContainsAny(candidate, " \t\n") {
			return candidate
		}
	}
	return strings.TrimSpace(handle)
}

// observeOwnerIdentity hydrates the stable Spawn-to-Task relation without
// interpreting Spawn tool completion as child Task completion. It is safe to
// call while opening or reopening the overlay.
func (v *subagentOutputView) observeOwnerIdentity(event SubagentEvent) {
	if v == nil || v.block == nil {
		return
	}
	if handle := strings.TrimSpace(event.TaskHandle); handle != "" {
		v.taskHandle = handle
	}
	if title := sanitizeSpawnHeaderArgs(event.Args); title != "" {
		v.title = title
	}
	if actor := subagentOutputActor("", v.title, v.taskHandle); actor != "" {
		v.actor = actor
		v.block.Actor = participantActorDisplayName(actor)
	}
}

func (m *Model) subagentOutputOwner(blockID, callID string) (SubagentEvent, bool) {
	if m == nil || m.doc == nil {
		return SubagentEvent{}, false
	}
	blockID = strings.TrimSpace(blockID)
	callID = strings.TrimSpace(callID)
	block, ok := m.doc.Find(blockID).(*MainACPTurnBlock)
	if !ok {
		// Only Main-scope Spawn is a product subagent owner. Participant Spawn is
		// an ordinary ACP tool call and cannot open or hydrate a child workspace.
		return SubagentEvent{}, false
	}
	events := block.Events
	var owner SubagentEvent
	found := false
	for _, event := range events {
		if event.Kind != SEToolCall || strings.TrimSpace(event.CallID) != callID ||
			event.Name != surfaceToolSpawn {
			continue
		}
		if !found {
			owner = event
			found = true
			continue
		}
		mergeSubagentOutputOwner(&owner, event)
	}
	return owner, found
}

func mergeSubagentOutputOwner(owner *SubagentEvent, update SubagentEvent) {
	if owner == nil {
		return
	}
	if update.Name != "" {
		owner.Name = update.Name
	}
	if update.Args != "" {
		owner.Args = update.Args
	}
	if update.FullArgs != "" {
		owner.FullArgs = update.FullArgs
	}
	if update.Output != "" {
		owner.Output = update.Output
	}
	if update.OutputMessageID != "" {
		owner.OutputMessageID = update.OutputMessageID
	}
	if update.OutputMessage != "" {
		owner.OutputMessage = update.OutputMessage
	}
	if update.TaskHandle != "" {
		owner.TaskHandle = update.TaskHandle
	}
	if update.Activity != "" {
		owner.Activity = update.Activity
	}
	if update.Done {
		owner.Done = true
		owner.Err = update.Err
		owner.EndedAt = update.EndedAt
	}
}
