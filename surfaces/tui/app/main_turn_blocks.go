package tuiapp

import (
	"strings"
	"time"
)

const (
	mainAnchorToolPrefix     = "tool:"
	mainAnchorApprovalPrefix = "approval:"
)

// Main ACP display is intentionally timeline-first: unanchored main events
// append to the current tail only. TurnID is kept as block metadata, not as a
// routing key. Stable entity anchors, such as tool call IDs and approval call
// IDs, are the only paths that may update an older block after a user barrier.
func (m *Model) ensureMainTimelineBlock(event TranscriptEvent) *MainACPTurnBlock {
	if m == nil || m.doc == nil {
		return nil
	}
	if blockID := strings.TrimSpace(m.mainTimelineTailID); blockID != "" {
		if block, _ := m.doc.Find(blockID).(*MainACPTurnBlock); block != nil {
			m.fillMainTimelineBlockMetadata(block, event)
			return block
		}
		m.mainTimelineTailID = ""
	}
	block := NewMainACPTurnBlock(strings.TrimSpace(event.TurnID))
	block.Historical = m.restoringHistory()
	m.fillMainTimelineBlockMetadata(block, event)
	m.appendMainTranscriptBlock(block)
	m.mainTimelineTailID = block.BlockID()
	m.markViewportStructureDirty()
	return block
}

func (m *Model) fillMainTimelineBlockMetadata(block *MainACPTurnBlock, event TranscriptEvent) {
	if block == nil {
		return
	}
	if strings.TrimSpace(block.TurnKey) == "" {
		block.TurnKey = strings.TrimSpace(event.TurnID)
	}
	if !event.OccurredAt.IsZero() && (block.StartedAt.IsZero() || event.OccurredAt.Before(block.StartedAt)) {
		block.StartedAt = event.OccurredAt
	}
}

func (m *Model) mainBlockForAnchor(event TranscriptEvent, anchor string) *MainACPTurnBlock {
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return m.ensureMainTimelineBlock(event)
	}
	if m.mainAnchorBlockIDs == nil {
		m.mainAnchorBlockIDs = map[string]string{}
	}
	if blockID := strings.TrimSpace(m.mainAnchorBlockIDs[anchor]); blockID != "" {
		if block, _ := m.doc.Find(blockID).(*MainACPTurnBlock); block != nil {
			if mainAnchorBlockAcceptsEvent(block, event) {
				m.fillMainTimelineBlockMetadata(block, event)
				return block
			}
		}
		delete(m.mainAnchorBlockIDs, anchor)
	}
	block := m.ensureMainTimelineBlock(event)
	if block != nil {
		m.mainAnchorBlockIDs[anchor] = block.BlockID()
	}
	return block
}

func mainAnchorBlockAcceptsEvent(block *MainACPTurnBlock, event TranscriptEvent) bool {
	if block == nil {
		return false
	}
	eventTurnID := strings.TrimSpace(event.TurnID)
	blockTurnKey := strings.TrimSpace(block.TurnKey)
	if eventTurnID != "" && blockTurnKey != "" && eventTurnID != blockTurnKey {
		return false
	}
	if !block.EndedAt.IsZero() {
		return eventTurnID != "" && blockTurnKey != "" && eventTurnID == blockTurnKey
	}
	return true
}

func mainToolAnchor(callID string) string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return ""
	}
	return mainAnchorToolPrefix + callID
}

func mainApprovalAnchor(callID string) string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return ""
	}
	return mainAnchorApprovalPrefix + callID
}

func (m *Model) mainTimelineBarrier() {
	if m == nil {
		return
	}
	blockID := strings.TrimSpace(m.mainTimelineTailID)
	if blockID == "" {
		return
	}
	if m.doc != nil {
		if block, _ := m.doc.Find(blockID).(*MainACPTurnBlock); block != nil {
			// A steer can precede the Host's snapshot of the current message.
			// End live append routing but keep typed snapshot targets.
			block.advanceNarrativeBoundary()
			m.markViewportBlockDirty(block.BlockID())
		}
	}
	m.mainTimelineTailID = ""
}

// mainNarrativeBlock keeps deltas in arrival order. A typed snapshot can
// repair a message split by local input before the Host applied that input.
// Only the newest fragment receives the portion still missing from the view.
func (m *Model) mainNarrativeBlock(event TranscriptEvent, text string) (*MainACPTurnBlock, string) {
	if (!event.Replacement && !event.Final) || event.MessageID == "" || event.TurnID == "" || m.restoringHistory() {
		return m.ensureMainTimelineBlock(event), text
	}
	kind := SEAssistant
	if event.NarrativeKind == TranscriptNarrativeReasoning {
		kind = SEReasoning
	}
	identity := narrativeSourceIdentityFromTranscriptEvent(event).stableKey()
	blocks := m.doc.Blocks()
	start := len(blocks)
scan:
	for start > 0 {
		switch b := blocks[start-1].(type) {
		case *UserNarrativeBlock:
			// Only local submissions can run ahead of the Host's snapshot.
			if !strings.HasPrefix(b.id, localInputPrefix) {
				break scan
			}
		case *MainACPTurnBlock:
			if b.TurnKey != event.TurnID || b.Historical || !b.EndedAt.IsZero() {
				break scan
			}
		}
		start--
	}
	var owner *MainACPTurnBlock
	var index int
	for _, item := range blocks[start:] {
		b, ok := item.(*MainACPTurnBlock)
		if !ok {
			continue
		}
		i, found := b.narrativeStream.finalTargetIndex(b.Events, kind, identity)
		if !found {
			continue
		}
		if owner != nil {
			earlier := &owner.Events[index]
			if rest, ok := strings.CutPrefix(text, earlier.Text); ok {
				text = rest
			} else {
				// A rewrite invalidated this fragment of the same typed message.
				replaceNarrativeEventFinal(earlier, "", event.OccurredAt)
				m.markViewportBlockDirty(owner.BlockID())
			}
		}
		owner, index = b, i
	}
	if owner == nil {
		owner = m.ensureMainTimelineBlock(event)
	}
	return owner, text
}

func (m *Model) finalizeMainTimelineTail(interrupted bool, err error) {
	if m == nil {
		return
	}
	blockID := strings.TrimSpace(m.mainTimelineTailID)
	if blockID == "" {
		return
	}
	block, _ := m.doc.Find(blockID).(*MainACPTurnBlock)
	if block == nil {
		m.mainTimelineTailID = ""
		return
	}
	state := "completed"
	switch {
	case interrupted:
		state = "interrupted"
	case err != nil:
		state = "failed"
	}
	block.SetStatus(state, "", "", time.Time{})
	m.captureLiveTurnDurationFromMainBlock(block)
	m.mainTimelineTailID = ""
}

func (m *Model) closeMainTimelineTailWithState(block *MainACPTurnBlock, occurredAt time.Time, state string) {
	if m == nil || block == nil {
		return
	}
	state = strings.TrimSpace(state)
	if state == "" {
		state = "completed"
	}
	block.SetStatus(state, "", "", occurredAt)
	if strings.TrimSpace(m.mainTimelineTailID) == strings.TrimSpace(block.BlockID()) {
		m.mainTimelineTailID = ""
	}
}

func (m *Model) mainTurnDividerLabel(block *MainACPTurnBlock) string {
	startedAt := block.StartedAt
	// User and participant barriers can split a Turn into multiple timeline
	// blocks. Its elapsed time includes the earlier blocks before this footer.
	if key := strings.TrimSpace(block.TurnKey); key != "" {
		blocks := m.doc.Blocks()
		for index := len(blocks) - 1; index >= 0; index-- {
			if _, ok := blocks[index].(*DividerBlock); ok {
				break
			}
			previous, ok := blocks[index].(*MainACPTurnBlock)
			if !ok {
				continue
			}
			if strings.TrimSpace(previous.TurnKey) != key {
				break
			}
			if !previous.StartedAt.IsZero() && (startedAt.IsZero() || previous.StartedAt.Before(startedAt)) {
				startedAt = previous.StartedAt
			}
		}
	}
	if startedAt.IsZero() || block.EndedAt.IsZero() || block.EndedAt.Before(startedAt) {
		return ""
	}
	return formatTurnDuration(block.EndedAt.Sub(startedAt))
}
