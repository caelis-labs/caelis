package tuiapp

import (
	"strings"
	"time"
	"unicode/utf8"
)

type ToolUpdateMeta struct {
	ScriptCompletion string
	// OccurredAt is the original projected event time, never a Surface clock.
	OccurredAt         time.Time
	ParentToolCallID   string
	ParentToolName     string
	ToolNameExplicit   bool
	TaskHandle         string
	TaskAction         string
	TaskInput          string
	TaskTargetKind     string
	MessageTarget      string
	ToolKind           string
	ToolTitle          string
	desktopWorld       *desktopWorldDisplay
	ExplorationVerb    string
	FullArgs           string
	MessageID          string
	ToolStatus         string
	ToolStatusExplicit bool
	OutputNarrative    bool
	OutputReplacement  bool
	ReplacedFields     []string
	// OutputAuthoritative marks a canonical semantic final that must replace a
	// transient preview for the same physical task panel.
	OutputAuthoritative  bool
	Terminal             bool
	OutputSynthetic      bool
	ClearSyntheticOutput bool
	OutputCollection     bool
	// OutputExact preserves typed structured-diff display bytes without
	// changing collection replacement or terminal append ownership.
	OutputExact    bool
	OutputTerminal bool
	DiffSummary    string
}

type toolEventUpdate struct {
	CallID          string
	Name            string
	Args            string
	Output          string
	Final           bool
	Err             bool
	Meta            ToolUpdateMeta
	SkipErroredOpen bool
}

func applyToolEventUpdate(events []SubagentEvent, update toolEventUpdate, toolIndex map[string]int) (out []SubagentEvent, changed bool, collapse bool) {
	out = events
	callID := strings.TrimSpace(update.CallID)
	name := strings.TrimSpace(update.Name)
	args := strings.TrimSpace(update.Args)
	toolKind := strings.TrimSpace(update.Meta.ToolKind)
	toolTitle := strings.TrimSpace(update.Meta.ToolTitle)
	explorationVerb := strings.TrimSpace(update.Meta.ExplorationVerb)
	fullArgs := strings.TrimSpace(update.Meta.FullArgs)
	// Canonical replay loses Location/monotonic representation. Keep the same
	// display instant for live and replay without changing the source event.
	occurredAt := update.Meta.OccurredAt.UTC()
	messageID := update.Meta.MessageID
	taskHandle := strings.TrimSpace(update.Meta.TaskHandle)
	taskAction := strings.ToLower(strings.TrimSpace(update.Meta.TaskAction))
	taskInput := strings.TrimSpace(update.Meta.TaskInput)
	taskTargetKind := strings.ToLower(strings.TrimSpace(update.Meta.TaskTargetKind))
	messageTarget := strings.TrimSpace(update.Meta.MessageTarget)
	authoritativeFinal := update.Meta.OutputAuthoritative || toolFinalOutputAuthoritative(update.Err, update.Meta.ToolStatus)
	openIdx := openToolEventIndexForUpdate(out, update, toolIndex)
	settledIdx := settledToolEventIndexForUpdate(out, callID)
	effectiveName := name
	existingIdx := openIdx
	if existingIdx < 0 {
		existingIdx = settledIdx
	}
	if existingIdx >= 0 && !containsToolField(update.Meta.ReplacedFields, "name") && !update.Meta.ToolNameExplicit && (effectiveName == "" || out[existingIdx].NameExplicit) {
		effectiveName = strings.TrimSpace(out[existingIdx].Name)
		name = effectiveName
		update.Meta.ToolNameExplicit = out[existingIdx].NameExplicit
	}
	semanticName := effectiveName
	if existingIdx >= 0 && update.Final {
		// Patch presence is display state and also applies to final snapshots.
		// Clear first so sparse-final recovery cannot resurrect removed fields.
		applyReplacedToolFields(&out[existingIdx], name, toolKind, toolTitle, args, fullArgs, update.Meta)
		if update.Meta.OutputReplacement {
			out[existingIdx].Output = ""
			out[existingIdx].DiffSummary = ""
			out[existingIdx].OutputMessage = ""
		}
	}
	output := normalizeToolEventOutput(update.Output, effectiveName, update.Meta.Terminal, update.Meta.OutputExact)
	if update.Meta.Terminal || update.Meta.OutputTerminal || effectiveName == surfaceToolRunCommand {
		output = boundedToolTerminalOutput(output)
	}
	if semanticName == surfaceToolTask && taskAction == "cancel" {
		args = taskCancelArgsWithLinkedCommand(args, out, taskHandle)
	}
	defer func() {
		updated := changed
		var moved bool
		out, moved = relocateApprovalReviewEventsAfterTool(out, callID)
		changed = changed || moved
		if update.Meta.ParentToolCallID != "" {
			for i := range out {
				if out[i].Kind == SEToolCall && out[i].CallID == callID {
					out[i].ParentToolCallID = update.Meta.ParentToolCallID
					out[i].ParentToolName = update.Meta.ParentToolName
				}
			}
		}
		if updated && !occurredAt.IsZero() {
			for i := range out {
				ev := &out[i]
				if ev.Kind != SEToolCall || ev.CallID != callID {
					continue
				}
				if !update.Final && (ev.StartedAt.IsZero() || occurredAt.Before(ev.StartedAt)) {
					ev.StartedAt = occurredAt
				}
				if update.Final && (ev.EndedAt.IsZero() || occurredAt.After(ev.EndedAt)) {
					ev.EndedAt = occurredAt
				}
			}
		}
		if changed && (update.Final || semanticName == "js_exec" || update.Meta.ParentToolName == "js_exec") {
			collapse = shouldDefaultCollapseCallID(out, callID)
		}
		updateToolEventIndex(toolIndex, out, callID)
	}()
	if settledIdx >= 0 && !update.Final {
		if update.Meta.ToolStatusExplicit {
			return out, changed, false
		}
		// A status-less tool_call_update is a sparse content/state patch. Merge
		// its present fields into the settled call while leaving Done/Err intact;
		// only an explicit non-terminal status is a stale lifecycle downgrade.
		mergeOpenToolEvent(&out[settledIdx], name, toolKind, toolTitle, args, fullArgs, output, messageID, taskHandle, taskAction, taskInput, taskTargetKind, semanticName, update.Meta)
		return out, true, false
	}
	if updateLinkedTerminalEvent(out, callID, semanticName, taskHandle, output, update.Final, update.Err, update.Meta) {
		changed = true
		if semanticName == surfaceToolSpawn {
			return out, changed, false
		}
		output = ""
	}
	if !update.Final {
		if i := openIdx; i >= 0 {
			ev := &out[i]
			mergeOpenToolEvent(ev, name, toolKind, toolTitle, args, fullArgs, output, messageID, taskHandle, taskAction, taskInput, taskTargetKind, semanticName, update.Meta)
			return out, true, false
		}
		out = append(out, SubagentEvent{
			Kind:             SEToolCall,
			CallID:           callID,
			Name:             name,
			NameExplicit:     update.Meta.ToolNameExplicit,
			ToolKind:         toolKind,
			Title:            toolTitle,
			desktopWorld:     update.Meta.desktopWorld,
			ExplorationVerb:  explorationVerb,
			Args:             args,
			StartArgs:        args,
			FullArgs:         fullArgs,
			Output:           output,
			DiffSummary:      update.Meta.DiffSummary,
			OutputMessageID:  messageID,
			OutputMessage:    output,
			OutputNarrative:  update.Meta.OutputNarrative,
			Terminal:         update.Meta.Terminal,
			OutputSynthetic:  update.Meta.OutputSynthetic,
			ScriptCompletion: update.Meta.ScriptCompletion,
			OutputCollection: update.Meta.OutputCollection,
			OutputTerminal:   update.Meta.OutputTerminal,
			TaskHandle:       taskHandle,
			TaskAction:       taskAction,
			TaskInput:        taskInput,
			TaskTargetKind:   taskTargetKind,
			MessageTarget:    messageTarget,
		})
		clearTaskWriteTerminalOwnership(&out[len(out)-1])
		return out, true, false
	}

	finalEvent := SubagentEvent{
		Kind:             SEToolCall,
		CallID:           callID,
		Name:             name,
		NameExplicit:     update.Meta.ToolNameExplicit,
		ToolKind:         toolKind,
		Title:            toolTitle,
		desktopWorld:     update.Meta.desktopWorld,
		ExplorationVerb:  explorationVerb,
		Args:             args,
		StartArgs:        args,
		FullArgs:         fullArgs,
		Output:           output,
		DiffSummary:      update.Meta.DiffSummary,
		OutputMessageID:  messageID,
		OutputMessage:    output,
		OutputNarrative:  update.Meta.OutputNarrative,
		Terminal:         update.Meta.Terminal,
		OutputSynthetic:  update.Meta.OutputSynthetic,
		ScriptCompletion: update.Meta.ScriptCompletion,
		OutputCollection: update.Meta.OutputCollection,
		OutputTerminal:   update.Meta.OutputTerminal,
		Done:             true,
		Err:              update.Err,
		TaskHandle:       taskHandle,
		TaskAction:       taskAction,
		TaskInput:        taskInput,
		TaskTargetKind:   taskTargetKind,
		MessageTarget:    messageTarget,
	}
	clearTaskWriteTerminalOwnership(&finalEvent)
	if i := openToolEventIndexForUpdate(out, update, toolIndex); i >= 0 {
		ev := &out[i]
		if !ev.Done {
			mergeOpenFinalToolEvent(ev, &finalEvent, authoritativeFinal)
			return out, true, collapse
		}
	}
	for i := len(out) - 1; i >= 0; i-- {
		ev := &out[i]
		if ev.Kind != SEToolCall || strings.TrimSpace(ev.CallID) != callID {
			continue
		}
		fillMissingFinalToolEventFromExisting(&finalEvent, *ev)
		if completedToolSnapshotsShareCallID(*ev, finalEvent) {
			mergeFinalToolEvent(ev, &finalEvent, authoritativeFinal)
			return out, true, collapse
		}
		break
	}
	if shouldSuppressAnonymousSyntheticFinalToolEvent(finalEvent) {
		return out, false, false
	}
	out = append(out, finalEvent)
	return out, true, collapse
}

func settledToolEventIndexForUpdate(events []SubagentEvent, callID string) int {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return -1
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.Kind == SEToolCall && strings.TrimSpace(event.CallID) == callID {
			if event.Done {
				return i
			}
			return -1
		}
	}
	return -1
}

func completedToolSnapshotsShareCallID(existing SubagentEvent, incoming SubagentEvent) bool {
	if !existing.Done || !incoming.Done || strings.TrimSpace(existing.CallID) == "" || strings.TrimSpace(existing.CallID) != strings.TrimSpace(incoming.CallID) {
		return false
	}
	return true
}

const (
	toolTerminalOutputBytes = 64 * 1024
	toolTerminalOutputLines = 5
)

// boundedToolTerminalOutput is the Surface-side safety net for terminal frames.
// Control remains the stream owner; this prevents a slow/reconnecting TUI from
// retaining the complete stdout history in its event model.
func boundedToolTerminalOutput(output string) string {
	if output == "" {
		return ""
	}
	raw := []byte(output)
	if len(raw) <= toolTerminalOutputBytes {
		return output
	}
	lines := strings.Split(output, "\n")
	if len(lines) > toolTerminalOutputLines+1 {
		lines = lines[len(lines)-(toolTerminalOutputLines+1):]
	}
	output = strings.Join(lines, "\n")
	raw = []byte(output)
	start := len(raw) - toolTerminalOutputBytes
	if start < 0 {
		start = 0
	}
	for start < len(raw) && !utf8.RuneStart(raw[start]) {
		start++
	}
	return "[Earlier output omitted]\n" + string(raw[start:])
}

func normalizeToolEventOutput(output string, effectiveName string, terminal, exact bool) string {
	if terminal || exact || surfaceIsTerminalPanelTool(effectiveName) {
		return output
	}
	return strings.TrimSpace(output)
}

// toolEventOwnsTerminalOutput is deliberately narrower than terminal-panel
// presentation. Standard ACP kind=execute and terminal anchors earn shell
// presentation, but only received terminal bytes or the built-in RunCommand
// identity make the retained output an append-only byte stream.
func toolEventOwnsTerminalOutput(ev SubagentEvent) bool {
	if isTaskControlEvent(ev) || ev.Name == surfaceToolSpawn {
		return false
	}
	return ev.OutputTerminal || ev.Name == surfaceToolRunCommand
}

func toolUpdateOwnsTerminalOutput(ev SubagentEvent, meta ToolUpdateMeta) bool {
	if isTaskControlEvent(ev) || ev.Name == surfaceToolSpawn {
		return false
	}
	return meta.OutputTerminal || ev.Name == surfaceToolRunCommand
}

func openToolEventIndexForUpdate(events []SubagentEvent, update toolEventUpdate, toolIndex map[string]int) int {
	callID := strings.TrimSpace(update.CallID)
	if callID == "" {
		return -1
	}
	if toolIndex != nil {
		if idx, ok := toolIndex[callID]; ok && validOpenToolEventForUpdate(events, idx, callID, update.SkipErroredOpen) {
			return idx
		}
	}
	for i := len(events) - 1; i >= 0; i-- {
		if validOpenToolEventForUpdate(events, i, callID, update.SkipErroredOpen) {
			return i
		}
	}
	return -1
}

func validOpenToolEventForUpdate(events []SubagentEvent, idx int, callID string, skipErroredOpen bool) bool {
	if idx < 0 || idx >= len(events) {
		return false
	}
	ev := events[idx]
	return ev.Kind == SEToolCall &&
		strings.TrimSpace(ev.CallID) == callID &&
		!ev.Done &&
		(!skipErroredOpen || !ev.Err)
}

func updateToolEventIndex(index map[string]int, events []SubagentEvent, callID string) {
	callID = strings.TrimSpace(callID)
	if index == nil || callID == "" {
		return
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == SEToolCall && strings.TrimSpace(events[i].CallID) == callID {
			index[callID] = i
			return
		}
	}
	delete(index, callID)
}

func mergeOpenToolEvent(ev *SubagentEvent, name, toolKind, toolTitle, args, fullArgs, output, messageID, taskHandle, taskAction, taskInput, taskTargetKind string, semanticName string, meta ToolUpdateMeta) {
	if meta.ScriptCompletion != "" {
		ev.ScriptCompletion = meta.ScriptCompletion
	}

	if ev == nil {
		return
	}
	applyReplacedToolFields(ev, name, toolKind, toolTitle, args, fullArgs, meta)
	if meta.ClearSyntheticOutput && ev.OutputSynthetic {
		// Clearing an exit observation removes only its derived placeholder;
		// exact process bytes remain owned by their independent output stream.
		resetToolEventOutputMode(ev)
		ev.Output = ""
		ev.OutputSynthetic = false
	}
	if meta.ToolNameExplicit || (strings.TrimSpace(ev.Name) == "" && strings.TrimSpace(name) != "") {
		ev.Name = name
		ev.NameExplicit = meta.ToolNameExplicit
	}
	if strings.TrimSpace(toolKind) != "" {
		ev.ToolKind = toolKind
	}
	if strings.TrimSpace(toolTitle) != "" {
		ev.Title = toolTitle
	}
	if meta.desktopWorld != nil {
		ev.desktopWorld = meta.desktopWorld
	}
	if explorationVerb := strings.TrimSpace(meta.ExplorationVerb); explorationVerb != "" {
		ev.ExplorationVerb = explorationVerb
	}
	preferredTaskHandle := preferredDisplayTaskHandle(ev.TaskHandle, taskHandle)
	if strings.TrimSpace(args) != "" {
		ev.Args = args
	}
	mergeStartArgs(ev, args, ev.Args)
	if strings.TrimSpace(fullArgs) != "" {
		ev.FullArgs = fullArgs
	}
	ev.TaskHandle = preferredTaskHandle
	if ev.TaskAction == "" {
		ev.TaskAction = taskAction
	}
	if ev.TaskInput == "" {
		ev.TaskInput = taskInput
	}
	if ev.TaskTargetKind == "" {
		ev.TaskTargetKind = taskTargetKind
	}
	if ev.MessageTarget == "" {
		ev.MessageTarget = strings.TrimSpace(meta.MessageTarget)
	}
	if isTaskWriteInteractionEvent(*ev) {
		// Task write records the stdin interaction only. Command bytes stay on
		// the RunCommand panel; child narrative stays on the Spawn overlay.
		ev.Terminal = false
		return
	}
	if meta.Terminal {
		ev.Terminal = true
	}
	// Spawn may carry a terminal relation for Task linkage, but its live output
	// is structured child narrative rather than terminal bytes and must retain
	// message scope.
	terminalOutput := toolUpdateOwnsTerminalOutput(*ev, meta)
	replaceCollection := (meta.OutputCollection || meta.OutputReplacement) && !meta.OutputNarrative
	preserveCollection := ev.OutputCollection && !meta.OutputCollection && !meta.OutputReplacement && !meta.OutputTerminal && !meta.OutputNarrative
	if !preserveCollection && (replaceCollection || meta.OutputReplacement || shouldMergeOpenToolOutput(semanticName, output, terminalOutput)) {
		if replaceCollection {
			resetToolEventOutputMode(ev)
			ev.Output = output
			ev.DiffSummary = meta.DiffSummary
			ev.OutputCollection = meta.OutputCollection
			ev.OutputTerminal = meta.OutputTerminal
		} else if terminalOutput {
			if meta.OutputTerminal && !ev.OutputTerminal && (semanticName != surfaceToolRunCommand || ev.OutputCollection) {
				resetToolEventOutputMode(ev)
			}
			if meta.OutputTerminal {
				// Control owns ordering and resume. Every terminal_output value that
				// reaches the Surface is the next exact FIFO delta.
				ev.Output += output
			} else {
				// A non-terminal RunCommand update is a producer delta too. Full
				// fallback results arrive as an atomic replacement delivery.
				ev.Output += output
			}
			ev.OutputCollection = false
			ev.OutputTerminal = true
		} else if meta.OutputNarrative || ev.OutputNarrative || semanticName == surfaceToolSpawn {
			if meta.OutputNarrative && ev.OutputCollection {
				resetToolEventOutputMode(ev)
			}
			if meta.OutputNarrative && meta.OutputReplacement {
				ev.Output, ev.OutputMessage = replaceSubagentNarrativeChunk(ev.Output, ev.OutputMessageID, ev.OutputMessage, output, messageID)
				ev.OutputNarrativeBoundary = false
			} else if meta.OutputNarrative && ev.OutputNarrativeBoundary {
				ev.Output = joinSubagentNarrativeMessages(ev.Output, output)
				ev.OutputMessage = output
				ev.OutputMessageID = ""
				ev.OutputNarrativeBoundary = false
			} else {
				ev.Output, ev.OutputMessage = mergeSubagentNarrativeChunk(ev.Output, ev.OutputMessageID, ev.OutputMessage, output, messageID)
			}
			if messageID != "" {
				ev.OutputMessageID = messageID
			}
		} else {
			// Standard ToolCallUpdate.Content replaces the content collection.
			// Only explicit child narrative and terminal byte streams append.
			ev.Output = output
			ev.DiffSummary = ""
			ev.OutputMessage = ""
			ev.OutputMessageID = ""
			ev.OutputCollection = false
			ev.OutputTerminal = false
		}
		if terminalOutput {
			ev.Output = boundedToolTerminalOutput(ev.Output)
		}
		ev.OutputNarrative = ev.OutputNarrative || meta.OutputNarrative
		ev.OutputSynthetic = false
	}
}

func resetToolEventOutputMode(ev *SubagentEvent) {
	if ev == nil {
		return
	}
	ev.Output = ""
	ev.DiffSummary = ""
	ev.OutputMessage = ""
	ev.OutputMessageID = ""
	ev.OutputSynthetic = false
	ev.OutputNarrative = false
	ev.OutputNarrativeBoundary = false
	ev.OutputCollection = false
	ev.OutputTerminal = false
}

func clearTaskWriteTerminalOwnership(ev *SubagentEvent) {
	if ev == nil || !isTaskWriteInteractionEvent(*ev) {
		return
	}
	ev.Terminal = false
	ev.OutputTerminal = false
	ev.OutputCollection = false
}

func shouldMergeOpenToolOutput(semanticName string, output string, terminal bool) bool {
	if output == "" {
		return false
	}
	if renderableTextHasContent(output) {
		return true
	}
	return terminal
}

func fillFinalToolEventFromExisting(finalEvent *SubagentEvent, existing SubagentEvent) {
	if finalEvent == nil {
		return
	}
	if strings.TrimSpace(finalEvent.Name) == "" && !finalEvent.NameExplicit {
		finalEvent.Name = strings.TrimSpace(existing.Name)
		finalEvent.NameExplicit = existing.NameExplicit
	}
	if shouldUseExistingArgsForFinal(*finalEvent, existing) {
		finalEvent.Args = strings.TrimSpace(existing.Args)
	}
	mergeStartArgs(finalEvent, existing.StartArgs, existing.Args, finalEvent.Args)
	if shouldUseExistingFullArgsForFinal(*finalEvent, existing) {
		finalEvent.FullArgs = strings.TrimSpace(existing.FullArgs)
	}
	if strings.TrimSpace(finalEvent.ToolKind) == "" {
		finalEvent.ToolKind = strings.TrimSpace(existing.ToolKind)
	}
	if strings.TrimSpace(finalEvent.Title) == "" {
		finalEvent.Title = strings.TrimSpace(existing.Title)
	}
	if strings.TrimSpace(finalEvent.ExplorationVerb) == "" {
		finalEvent.ExplorationVerb = strings.TrimSpace(existing.ExplorationVerb)
	}
	if strings.TrimSpace(finalEvent.MessageTarget) == "" {
		finalEvent.MessageTarget = strings.TrimSpace(existing.MessageTarget)
	}
	if !finalEvent.Terminal {
		finalEvent.Terminal = existing.Terminal
	}
	clearTaskWriteTerminalOwnership(finalEvent)
}

func shouldUseExistingArgsForFinal(finalEvent SubagentEvent, existing SubagentEvent) bool {
	if strings.TrimSpace(finalEvent.Args) == "" {
		return true
	}
	if strings.TrimSpace(finalEvent.FullArgs) == "" && toolPanelEventHasHiddenToolArgs(existing) {
		// Preserve an existing preview/full pair unless the completion supplies
		// a new full representation for the replacement preview.
		return true
	}
	if finalEvent.Name != surfaceToolSpawn {
		return false
	}
	// A final preview accompanied by its full Spawn invocation is one
	// authoritative display pair. Comparing the folded previews by rune count
	// can otherwise prefer the start row solely because middle truncation
	// trimmed one more space, discarding a handle added by the result.
	if strings.TrimSpace(finalEvent.FullArgs) != "" {
		return false
	}
	return shouldReplaceSpawnDisplayArgs(finalEvent.Args, existing.Args)
}

func shouldUseExistingFullArgsForFinal(finalEvent SubagentEvent, existing SubagentEvent) bool {
	if strings.TrimSpace(finalEvent.FullArgs) == "" {
		return true
	}
	if finalEvent.Name != surfaceToolSpawn {
		return false
	}
	return shouldReplaceSpawnDisplayArgs(finalEvent.FullArgs, existing.FullArgs)
}

func fillMissingFinalToolEventFromExisting(finalEvent *SubagentEvent, existing SubagentEvent) {
	if finalEvent == nil {
		return
	}
	if strings.TrimSpace(finalEvent.Name) == "" && !finalEvent.NameExplicit {
		finalEvent.Name = strings.TrimSpace(existing.Name)
		finalEvent.NameExplicit = existing.NameExplicit
	}
	if strings.TrimSpace(finalEvent.Args) == "" {
		finalEvent.Args = strings.TrimSpace(existing.Args)
	}
	mergeStartArgs(finalEvent, existing.StartArgs, existing.Args, finalEvent.Args)
	if strings.TrimSpace(finalEvent.FullArgs) == "" {
		finalEvent.FullArgs = strings.TrimSpace(existing.FullArgs)
	}
	if strings.TrimSpace(finalEvent.ToolKind) == "" {
		finalEvent.ToolKind = strings.TrimSpace(existing.ToolKind)
	}
	if strings.TrimSpace(finalEvent.Title) == "" {
		finalEvent.Title = strings.TrimSpace(existing.Title)
	}
	if strings.TrimSpace(finalEvent.ExplorationVerb) == "" {
		finalEvent.ExplorationVerb = strings.TrimSpace(existing.ExplorationVerb)
	}
	if strings.TrimSpace(finalEvent.MessageTarget) == "" {
		finalEvent.MessageTarget = strings.TrimSpace(existing.MessageTarget)
	}
	if !finalEvent.Terminal {
		finalEvent.Terminal = existing.Terminal
	}
	clearTaskWriteTerminalOwnership(finalEvent)
}

func mergeFinalToolEvent(ev *SubagentEvent, finalEvent *SubagentEvent, authoritativeFinal bool) {
	if ev == nil || finalEvent == nil {
		return
	}
	fillMissingFinalToolEventFromExisting(finalEvent, *ev)
	// Exact runtime identity is established once for a call. Sparse ACP patches
	// may omit it, and a later compatibility snapshot must not replace it with
	// an alias or a coarse standard kind.
	if existingName := strings.TrimSpace(ev.Name); existingName != "" {
		finalEvent.Name = existingName
	}
	if finalEvent.ScriptCompletion != "" {
		ev.ScriptCompletion = finalEvent.ScriptCompletion
	}
	ev.Name = finalEvent.Name
	ev.ToolKind = finalEvent.ToolKind
	ev.Title = finalEvent.Title
	if finalEvent.desktopWorld != nil {
		ev.desktopWorld = finalEvent.desktopWorld
	}
	ev.ExplorationVerb = finalEvent.ExplorationVerb
	ev.Args = finalEvent.Args
	mergeStartArgs(ev, finalEvent.StartArgs, finalEvent.Args)
	ev.FullArgs = finalEvent.FullArgs
	ev.MessageTarget = firstNonEmpty(finalEvent.MessageTarget, ev.MessageTarget)
	ev.Terminal = ev.Terminal || finalEvent.Terminal
	clearTaskWriteTerminalOwnership(ev)
	if finalToolOutputShouldReplace(*ev, *finalEvent, authoritativeFinal) {
		ev.Output = finalEvent.Output
		ev.DiffSummary = finalEvent.DiffSummary
		ev.OutputMessageID = finalEvent.OutputMessageID
		ev.OutputMessage = finalEvent.OutputMessage
		ev.OutputSynthetic = finalEvent.OutputSynthetic
		ev.OutputCollection = finalEvent.OutputCollection
		ev.OutputTerminal = finalEvent.OutputTerminal
	}
	if !isTaskWriteInteractionEvent(*ev) {
		ev.OutputNarrative = ev.OutputNarrative || finalEvent.OutputNarrative
	}
	ev.Done = true
	ev.Err = finalEvent.Err
	ev.TaskHandle = preferredDisplayTaskHandle(ev.TaskHandle, finalEvent.TaskHandle)
	if ev.TaskAction == "" {
		ev.TaskAction = finalEvent.TaskAction
	}
	if ev.TaskInput == "" {
		ev.TaskInput = finalEvent.TaskInput
	}
	if ev.TaskTargetKind == "" {
		ev.TaskTargetKind = finalEvent.TaskTargetKind
	}
}

func mergeOpenFinalToolEvent(ev *SubagentEvent, finalEvent *SubagentEvent, authoritativeFinal bool) {
	if ev == nil || finalEvent == nil {
		return
	}
	fillFinalToolEventFromExisting(finalEvent, *ev)
	mergeFinalToolEvent(ev, finalEvent, authoritativeFinal)
}

func mergeStartArgs(dst *SubagentEvent, candidates ...string) {
	if dst == nil || strings.TrimSpace(dst.StartArgs) != "" {
		return
	}
	dst.StartArgs = firstTrimmed(candidates...)
}

func finalToolOutputShouldReplace(existing SubagentEvent, finalEvent SubagentEvent, authoritativeFinal bool) bool {
	if isTaskWriteInteractionEvent(existing) || isTaskWriteInteractionEvent(finalEvent) {
		return finalEvent.Err && renderableTextHasContent(finalEvent.Output)
	}
	semanticName := existing.Name
	subagentTool := semanticName == surfaceToolSpawn
	if authoritativeFinal && subagentTool && renderableTextHasContent(finalEvent.Output) {
		return true
	}
	if finalEvent.OutputCollection && semanticName != surfaceToolSpawn &&
		(semanticName != surfaceToolRunCommand || existing.OutputCollection) {
		return true
	}
	// An omitted final content field closes the lifecycle but does not replace
	// the latest standard ACP collection. Presence is authoritative even when
	// that collection is explicitly empty.
	if existing.OutputCollection && !finalEvent.OutputCollection && !finalEvent.OutputTerminal {
		return false
	}
	if finalEvent.OutputSynthetic && renderableTextHasContent(existing.Output) {
		return false
	}
	if subagentTool && existing.OutputNarrative {
		return subagentFinalOutputShouldReplace(existing.Output, finalEvent.Output)
	}
	// A terminal close/final frame may legitimately carry no bytes. Repeated
	// canonical finals must never turn an already rendered command transcript
	// into an empty panel merely because the first final marked it Done.
	if toolEventOwnsTerminalOutput(existing) &&
		renderableTextHasContent(existing.Output) &&
		!renderableTextHasContent(finalEvent.Output) {
		return false
	}
	if existing.Done {
		return true
	}
	if !toolEventOwnsTerminalOutput(existing) {
		return true
	}
	if shouldPreserveTerminalOutputFromNonTerminalFinal(existing, finalEvent) {
		return false
	}
	return renderableTextHasContent(finalEvent.Output)
}

func toolFinalOutputAuthoritative(isErr bool, status string) bool {
	if isErr {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "cancelled", "canceled", "interrupted":
		return true
	default:
		return false
	}
}

// subagentFinalOutputShouldReplace keeps already rendered semantic child
// narrative when the parent tool result only contains a truncated final
// preview. A final value is authoritative when no live narrative was received
// or when it contains the live value as a prefix and therefore demonstrably
// completes it.
func subagentFinalOutputShouldReplace(existing string, final string) bool {
	existing = strings.TrimSpace(sanitizeRenderableText(existing))
	final = strings.TrimSpace(sanitizeRenderableText(final))
	switch {
	case final == "":
		return false
	case existing == "":
		return true
	case final == existing:
		return true
	case strings.HasPrefix(final, existing):
		return true
	default:
		return false
	}
}

func shouldPreserveTerminalOutputFromNonTerminalFinal(existing SubagentEvent, finalEvent SubagentEvent) bool {
	if finalEvent.OutputTerminal || !renderableTextHasContent(existing.Output) {
		return false
	}
	return existing.Terminal
}

func shouldSuppressAnonymousSyntheticFinalToolEvent(ev SubagentEvent) bool {
	if !ev.Done || !ev.OutputSynthetic {
		return false
	}
	return strings.TrimSpace(ev.Name) == "" &&
		strings.TrimSpace(ev.ToolKind) == "" &&
		strings.TrimSpace(ev.Args) == "" &&
		strings.TrimSpace(ev.FullArgs) == ""
}

func preferredDisplayTaskHandle(current string, candidate string) string {
	current = strings.TrimSpace(current)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return current
	}
	if current == "" {
		return candidate
	}
	if strings.EqualFold(current, candidate) {
		return current
	}
	candidateHandle := taskHandleDisplay(candidate)
	if candidateHandle == "" {
		return current
	}
	currentHandle := taskHandleDisplay(current)
	if currentHandle == "" || strings.EqualFold(currentHandle, "self") {
		return candidate
	}
	return current
}

func applyReplacedToolFields(ev *SubagentEvent, name, kind, title, args, fullArgs string, meta ToolUpdateMeta) {
	if ev == nil {
		return
	}
	for _, field := range meta.ReplacedFields {
		switch field {
		case "name":
			ev.Name, ev.NameExplicit = name, meta.ToolNameExplicit
		case "title":
			ev.Title = title
		case "kind":
			ev.ToolKind = kind
		case "rawInput":
			ev.Args, ev.FullArgs, ev.StartArgs = args, fullArgs, args
		}
	}
}
