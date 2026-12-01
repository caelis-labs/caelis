package tuiapp

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/surfaces/internal/transcript"
)

type transcriptToolMutation struct {
	callID string
	name   string
	args   string
	stream string
	output string
	final  bool
	err    bool
	meta   ToolUpdateMeta
}

func transcriptToolMutationFromEvent(event TranscriptEvent) transcriptToolMutation {
	return transcriptToolMutation{
		callID: event.ToolCallID,
		name:   event.ToolName,
		args:   event.ToolArgs,
		stream: firstNonEmpty(strings.TrimSpace(event.ToolStream), "stdout"),
		output: event.ToolOutput,
		final:  event.Final,
		err:    event.ToolError,
		meta:   transcriptToolUpdateMeta(event),
	}
}

func (m *Model) applyTranscriptToolToParticipant(event TranscriptEvent, mutation transcriptToolMutation) (tea.Model, tea.Cmd) {
	if action, hidden := hiddenTaskControlAction(event); hidden {
		mutation.meta.TaskAction = action
		var changed bool
		block := m.findParticipantTurnBlock(transcriptParticipantTurnKey(event))
		if block != nil {
			bindParticipantTurnBlock(block, event)
			result := applyTranscriptEventToParticipantTurn(block, event, participantTurnTranscriptPolicy{
				actor:           participantTurnTranscriptActor(event),
				hideTaskControl: true,
			})
			if result.changed {
				m.markViewportBlockDirty(block.BlockID())
				changed = true
			}
		}
		if !changed {
			// No participant narrative exists yet, so there is no segment to
			// seal and no empty presentation block should be manufactured.
			return m, nil
		}
		return m, m.requestStreamViewportSync()
	}
	block := m.ensureParticipantTurnBlock(transcriptParticipantTurnKey(event), participantTranscriptActor(event))
	if block == nil {
		return m, nil
	}
	bindParticipantTurnBlock(block, event)
	result := applyTranscriptEventToParticipantTurn(block, event, participantTurnTranscriptPolicy{
		actor: participantTurnTranscriptActor(event),
	})
	if !result.changed {
		return m, nil
	}
	m.markViewportBlockDirty(block.BlockID())
	return m, m.requestStreamViewportSync()
}

func (m *Model) applyTranscriptToolToSubagent(event TranscriptEvent, mutation transcriptToolMutation) (tea.Model, tea.Cmd) {
	if eventTargetsParentToolPanel(event) {
		// Task is a control surface. Child tools belong on the Spawn overlay,
		// never as activity or narrative state on a Task write row.
		if parentToolIsTaskControl(event.AnchorToolName) {
			return m, nil
		}
		m.markAnchoredSubagentNarrativeBoundary(event)
		if block := m.updateAnchoredSubagentActivity(event, mutation); block != nil {
			m.markViewportBlockDirty(block.BlockID())
			return m, m.requestStreamViewportSync()
		}
		return m, nil
	}
	return m.applyTranscriptToolToParticipant(event, mutation)
}

func (m *Model) updateAnchoredSubagentActivity(event TranscriptEvent, mutation transcriptToolMutation) *MainACPTurnBlock {
	if m == nil || m.doc == nil {
		return nil
	}
	if _, hidden := hiddenTaskControlAction(event); hidden {
		return nil
	}
	activity := anchoredSubagentActivityText(event, mutation)
	if activity == "" {
		return nil
	}
	callID := strings.TrimSpace(event.AnchorToolCallID)
	if event.AnchorToolName == "js_exec" {
		callID = m.subagentOutputEventKey(event)
	}
	taskID := strings.TrimSpace(event.ScopeID)
	for _, docBlock := range m.doc.Blocks() {
		block, ok := docBlock.(*MainACPTurnBlock)
		if !ok || !mainACPBlockHasToolCall(block, callID) {
			continue
		}
		if block.setSubagentActivity(callID, taskID, activity) {
			return block
		}
	}
	return nil
}

func anchoredSubagentActivityText(event TranscriptEvent, mutation transcriptToolMutation) string {
	name := firstTrimmed(mutation.name, event.ToolTitle, event.ToolKind, "tool")
	args := strings.TrimSpace(mutation.args)
	activity := name
	if args != "" && !strings.EqualFold(args, name) {
		activity += " " + args
	}
	if output := strings.TrimSpace(sanitizeRenderableText(mutation.output)); output != "" {
		activity += "\n" + output
	}
	return summarizeACPToolPanelText(activity, false)
}

func (m *Model) markAnchoredSubagentNarrativeBoundary(event TranscriptEvent) {
	if m == nil || m.doc == nil {
		return
	}
	callID := strings.TrimSpace(event.AnchorToolCallID)
	if event.AnchorToolName == "js_exec" {
		callID = m.subagentOutputEventKey(event)
	}
	taskID := strings.TrimSpace(event.ScopeID)
	for _, docBlock := range m.doc.Blocks() {
		block, ok := docBlock.(*MainACPTurnBlock)
		if !ok || !mainACPBlockHasToolCall(block, callID) {
			continue
		}
		if block.markSubagentNarrativeBoundary(callID, taskID) {
			return
		}
	}
}

func (m *Model) applyTranscriptToolToMain(event TranscriptEvent, mutation transcriptToolMutation) (tea.Model, tea.Cmd) {
	if action, hidden := hiddenTaskControlAction(event); hidden {
		mutation.meta.TaskAction = action
		if m.doc != nil {
			if block, _ := m.doc.Find(strings.TrimSpace(m.mainTimelineTailID)).(*MainACPTurnBlock); block != nil {
				block.advanceNarrativeBoundaryWithGap()
				m.markViewportBlockDirty(block.BlockID())
			}
		}
		return m, m.requestStreamViewportSync()
	}
	block := m.mainBlockForStreamOwner(event, mutation)
	if block == nil {
		block = m.mainBlockForAnchor(event, mainToolAnchor(mutation.callID))
	}
	if block == nil {
		return m, nil
	}
	block.UpdateToolWithMeta(mutation.callID, mutation.name, mutation.args, mutation.output, mutation.final, mutation.err, mutation.meta)
	m.observeToolPresentationOwner(block, event)
	m.markViewportBlockDirty(block.BlockID())
	return m, m.requestStreamViewportSync()
}

// TASK wait/read/cancel remain canonical model-visible observations, but they
// are control mechanics rather than transcript panels. The TUI reports
// wait/cancel activity in the running hint and consumes the physical row here.
// Read/wait observations may still repair their owning command panel before
// being consumed.
//
// Hide wait/read/cancel unless the control invocation itself failed. Observing
// a failed, cancelled, or interrupted target is not a Task-tool failure; that
// outcome belongs on the RunCommand or Spawn owner. Task write remains visible
// as a compact interaction row.
func hiddenTaskControlAction(event TranscriptEvent) (string, bool) {
	if collaborationObservationTool(event.ToolName) {
		return "observe", !toolFinalOutputAuthoritative(event.ToolError, event.ToolStatus)
	}
	if collaborationMCPTool(event.Meta) == surfaceToolSpawn {
		// The authenticated MCP invocation uses Runtime's native StartThread.
		// Its canonical row owns the spawned child and any navigable Task.
		return "observe", !toolFinalOutputAuthoritative(event.ToolError, event.ToolStatus)
	}
	if event.ToolName != surfaceToolTask && !standardACPWaitControl(event) {
		return "", false
	}
	action := strings.ToLower(strings.TrimSpace(event.ToolTaskAction))
	switch action {
	case "wait", "read", "cancel":
		if taskControlInvocationFailed(event) {
			return action, false
		}
		return action, true
	default:
		return "", false
	}
}

func taskControlInvocationFailed(event TranscriptEvent) bool {
	if !event.Final {
		return false
	}
	if !event.ToolError && !strings.EqualFold(strings.TrimSpace(event.ToolStatus), "failed") {
		return false
	}
	// A terminal target snapshot means the control call observed the owner.
	// A control failure can still carry the last known running or waiting state.
	if taskControlObservedTerminalTarget(event) {
		return false
	}
	return true
}

func taskControlObservedTerminalTarget(event TranscriptEvent) bool {
	switch strings.ToLower(strings.TrimSpace(event.ToolTaskState)) {
	case "completed", "failed", "interrupted", "cancelled", "canceled", "terminated", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func bindParticipantTurnBlock(block *ParticipantTurnBlock, event TranscriptEvent) {
	if block == nil {
		return
	}
	participantID := transcriptParticipantLaneID(event)
	if participantID != "" && (block.ParticipantID == "" || block.ParticipantID == participantID) {
		block.ParticipantID = participantID
	}
}

func transcriptParticipantLaneID(event TranscriptEvent) string {
	return firstNonEmpty(
		strings.TrimSpace(event.ParticipantID),
		strings.TrimSpace(event.ScopeID),
	)
}

// mainBlockForStreamOwner lets a later TaskStream record deliver bytes to the
// original async tool panel. Cross-Turn routing is deliberately limited to
// projector-owned stream frames and requires both physical task and call
// identity, so an ordinary reused CallID still starts in the current Turn.
func (m *Model) mainBlockForStreamOwner(event TranscriptEvent, mutation transcriptToolMutation) *MainACPTurnBlock {
	if m == nil || m.doc == nil {
		return nil
	}
	mode := strings.ToLower(transcript.MetaString(event.Meta, "caelis", "runtime", "stream", "mode"))
	if mode != "append" && mode != "final" {
		return nil
	}
	callID := strings.TrimSpace(mutation.callID)
	taskID := strings.TrimSpace(mutation.meta.TaskHandle)
	if callID == "" || taskID == "" {
		return nil
	}
	blocks := m.doc.Blocks()
	for i := len(blocks) - 1; i >= 0; i-- {
		block, ok := blocks[i].(*MainACPTurnBlock)
		if !ok || !mainACPBlockHasStreamOwner(block, callID, taskID, mutation.name) {
			continue
		}
		return block
	}
	return nil
}

func mainACPBlockHasStreamOwner(block *MainACPTurnBlock, callID string, taskID string, toolName string) bool {
	return mainACPBlockStreamOwnerCount(block, callID, taskID, toolName) > 0
}

func mainACPBlockStreamOwnerCount(block *MainACPTurnBlock, callID string, taskID string, toolName string) int {
	if block == nil {
		return 0
	}
	callID = strings.TrimSpace(callID)
	taskID = strings.TrimSpace(taskID)
	semanticName := toolName
	count := 0
	for i := len(block.Events) - 1; i >= 0; i-- {
		event := block.Events[i]
		if event.Kind != SEToolCall ||
			(callID != "" && strings.TrimSpace(event.CallID) != callID) ||
			!sameTaskHandle(event.TaskHandle, taskID) {
			continue
		}
		eventName := event.Name
		if semanticName != "" && eventName != "" && eventName != semanticName {
			continue
		}
		count++
	}
	return count
}
