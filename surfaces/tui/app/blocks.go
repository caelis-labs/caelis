package tuiapp

import (
	"strconv"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"

	"github.com/charmbracelet/x/ansi"
)

// ---------------------------------------------------------------------------
// TranscriptBlock — a single committed log/system/user line.
// ---------------------------------------------------------------------------

type TranscriptBlock struct {
	id        string
	Raw       string
	Style     tuikit.LineStyle
	PreStyled bool // if true, Raw already contains ANSI styling
}

func NewTranscriptBlock(raw string, style tuikit.LineStyle) *TranscriptBlock {
	return &TranscriptBlock{id: nextBlockID(), Raw: raw, Style: style}
}

func (b *TranscriptBlock) BlockID() string { return b.id }
func (b *TranscriptBlock) Kind() BlockKind { return BlockTranscript }
func (b *TranscriptBlock) Render(ctx BlockRenderContext) []RenderedRow {
	if b.PreStyled {
		return []RenderedRow{StyledRow(b.id, b.Raw)}
	}
	colored := tuikit.ColorizeLogLine(b.Raw, b.Style, ctx.Theme)
	gutter := tuikit.LineExtraGutter(b.Style)
	styled := gutter + colored
	return []RenderedRow{StyledRow(b.id, styled)}
}

// ---------------------------------------------------------------------------
// SpacerBlock — an empty line for visual separation. Reuses BlockTranscript.
// ---------------------------------------------------------------------------

func NewSpacerBlock() *TranscriptBlock {
	return &TranscriptBlock{id: nextBlockID(), Raw: "", Style: tuikit.LineStyleDefault}
}

// ---------------------------------------------------------------------------
// UserNarrativeBlock — finalized user message rendered as plain text.
// ---------------------------------------------------------------------------

type UserNarrativeBlock struct {
	operationID, inputTurnID string
	observedMessage          string
	observedReplacement      bool
	id                       string
	Raw                      string // user's display text (without the "> " prefix)
}

func NewUserNarrativeBlock(text string) *UserNarrativeBlock {
	return &UserNarrativeBlock{id: nextBlockID(), Raw: strings.TrimSpace(text)}
}

func (b *UserNarrativeBlock) BlockID() string { return b.id }
func (b *UserNarrativeBlock) Kind() BlockKind { return BlockTranscript }
func (b *UserNarrativeBlock) Render(ctx BlockRenderContext) []RenderedRow {
	if b.Raw == "" {
		return nil
	}
	return RenderTextWithContext(ctx, TextRenderRequest{
		Kind:           TextUser,
		Mode:           RenderPlain,
		MarkdownPolicy: MarkdownNone,
		Raw:            b.Raw,
		Prefix:         userNarrativePrefix,
		BlockID:        b.id,
		LineStyle:      tuikit.LineStyleUser,
	}).Rows
}

// ---------------------------------------------------------------------------
// MainACPTurnBlock – root ACP-controlled turn in the main transcript.
// ---------------------------------------------------------------------------

type MainACPTurnBlock struct {
	// Historical marks a Turn reconstructed from Session history replay rather
	// than created by the live Session. Only historical Turns may fold to
	// narrative-only rendering; a live Turn keeps its full execution trace for
	// the lifetime of the Session. ParticipantTurnBlock carries the same field.
	Historical            bool
	followedByUser        bool
	id                    string
	TurnKey               string
	Status                string
	StartedAt             time.Time
	EndedAt               time.Time
	Events                []SubagentEvent
	ExpandedTools         map[string]bool
	ExpandedToolOutput    map[string]bool
	ToolPanelScroll       map[string]toolPanelScrollState
	ExpandedThought       map[string]bool
	ExpandedExplore       map[string]bool
	ExpandedAgentMessages map[string]bool
	explorationProjection explorationProjectionState
	scriptPreviews        scriptPreviews
	toolPanelRenderCache  map[string]toolOutputRenderCache
	toolEventIndex        map[string]int
	compactHeightBudget   compactHeightBudgetState
	narrativeStream       narrativeStreamState
}

func NewMainACPTurnBlock(turnKey string) *MainACPTurnBlock {
	return &MainACPTurnBlock{
		id:             nextBlockID(),
		TurnKey:        strings.TrimSpace(turnKey),
		Status:         "running",
		StartedAt:      time.Now(),
		toolEventIndex: map[string]int{},
	}
}

func (b *MainACPTurnBlock) BlockID() string { return b.id }
func (b *MainACPTurnBlock) Kind() BlockKind { return BlockMainACPTurn }

func (b *MainACPTurnBlock) UpdateTool(callID, name, args, output string, final bool, err bool) {
	b.UpdateToolWithMeta(callID, name, args, output, final, err, ToolUpdateMeta{})
}

func (b *MainACPTurnBlock) UpdateToolWithMeta(callID, name, args, output string, final bool, err bool, meta ToolUpdateMeta) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	eventCount := len(b.Events)
	events, _, collapse := applyToolEventUpdate(b.Events, toolEventUpdate{
		CallID: callID,
		Name:   name,
		Args:   args,
		Output: output,
		Final:  final,
		Err:    err,
		Meta:   meta,
	}, b.toolEventIndex)
	b.Events = events
	if len(b.Events) > eventCount {
		b.advanceNarrativeBoundary()
	}
	if collapse {
		if _, chosen := b.ExpandedTools[strings.TrimSpace(callID)]; !chosen {
			b.setToolPanelExpanded(strings.TrimSpace(callID), false)
		}
	}
}

func (b *MainACPTurnBlock) markSubagentNarrativeBoundary(callID string, taskID string) bool {
	if b == nil {
		return false
	}
	callID = strings.TrimSpace(callID)
	taskID = strings.TrimSpace(taskID)
	for index := len(b.Events) - 1; index >= 0; index-- {
		event := &b.Events[index]
		if event.Kind != SEToolCall || isTaskControlEvent(*event) {
			continue
		}
		direct := callID != "" && strings.TrimSpace(event.CallID) == callID
		linked := taskID != "" && strings.TrimSpace(event.TaskHandle) == taskID &&
			event.Name == surfaceToolSpawn
		if !direct && !linked {
			continue
		}
		event.OutputNarrativeBoundary = true
		return true
	}
	return false
}

func (b *MainACPTurnBlock) setSubagentActivity(callID string, taskID string, activity string) bool {
	if b == nil {
		return false
	}
	callID = strings.TrimSpace(callID)
	taskID = strings.TrimSpace(taskID)
	activity = strings.TrimSpace(activity)
	if activity == "" {
		return false
	}
	for index := len(b.Events) - 1; index >= 0; index-- {
		event := &b.Events[index]
		if event.Kind != SEToolCall || event.Done || isTaskControlEvent(*event) {
			continue
		}
		direct := callID != "" && strings.TrimSpace(event.CallID) == callID
		linked := taskID != "" && strings.TrimSpace(event.TaskHandle) == taskID &&
			event.Name == surfaceToolSpawn
		if !direct && !linked {
			continue
		}
		event.Activity = activity
		return true
	}
	return false
}

func shouldReplaceSpawnDisplayArgs(existing string, incoming string) bool {
	existing = sanitizeSpawnHeaderArgs(strings.TrimSpace(existing))
	incoming = sanitizeSpawnHeaderArgs(strings.TrimSpace(incoming))
	if incoming == "" || incoming == existing {
		return false
	}
	if existing == "" {
		return true
	}
	if !strings.Contains(existing, ":") && strings.Contains(incoming, ":") {
		return true
	}
	return len([]rune(incoming)) > len([]rune(existing)) &&
		(strings.HasPrefix(incoming, existing+":") || strings.Contains(incoming, ":"))
}

func (b *MainACPTurnBlock) UpdatePlan(entries []planEntryState) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	if n := len(b.Events); n > 0 && b.Events[n-1].Kind == SEPlan {
		b.Events[n-1].PlanEntries = entries
		return
	}
	b.Events = append(b.Events, SubagentEvent{
		Kind:        SEPlan,
		PlanEntries: entries,
	})
	b.advanceNarrativeBoundary()
}

func (b *MainACPTurnBlock) AddAgentCommunication(event SubagentEvent) {
	if b == nil || event.Kind != SEAgentCommunication {
		return
	}
	if patchAgentCommunicationEvents(b.Events, event) {
		return
	}
	if !event.communicationReplacement && (strings.TrimSpace(event.Text) == "" || subagentEventsContainAgentCommunication(b.Events, event)) {
		return
	}
	b.clearTransientRetryNotice()
	closeLatestReasoningTiming(b.Events, event.StartedAt)
	b.Events = append(b.Events, event)
	b.advanceNarrativeBoundary()
}

func (b *MainACPTurnBlock) SetStatus(state string, approvalTool string, approvalCommand string, occurredAt time.Time) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	b.Status = strings.ToLower(strings.TrimSpace(state))
	collapseTools := false
	switch b.Status {
	case "completed", "failed", "interrupted", "cancelled", "canceled", "terminated":
		b.closeNarrativeStream()
		if b.EndedAt.IsZero() {
			collapseTools = true
			if !occurredAt.IsZero() {
				b.EndedAt = occurredAt
			} else {
				b.EndedAt = time.Now()
			}
		}
	default:
		b.EndedAt = time.Time{}
	}
	if collapseTools {
		b.collapseAllToolPanels()
	}
	if !strings.EqualFold(b.Status, "waiting_approval") {
		return
	}
	if n := len(b.Events); n > 0 && b.Events[n-1].Kind == SEApproval {
		b.Events[n-1].ApprovalTool = strings.TrimSpace(approvalTool)
		b.Events[n-1].ApprovalCommand = strings.TrimSpace(approvalCommand)
		return
	}
	b.Events = append(b.Events, SubagentEvent{
		Kind:            SEApproval,
		ApprovalTool:    strings.TrimSpace(approvalTool),
		ApprovalCommand: strings.TrimSpace(approvalCommand),
	})
	b.advanceNarrativeBoundary()
}

func (b *MainACPTurnBlock) AddApprovalReviewEvent(callID, tool, command, status, text string) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	var insertedAt int
	b.Events, _, insertedAt = addApprovalReviewSubagentEvent(b.Events, callID, tool, command, status, text)
	if insertedAt == len(b.Events)-1 {
		b.advanceNarrativeBoundary()
	}
}

func (b *MainACPTurnBlock) transcriptRenderOptions() acpTranscriptRenderOptions {
	return acpTranscriptRenderOptions{
		UseStatusPlaceholder:    true,
		PlaceholderAsMeta:       true,
		FollowedByUser:          b.followedByUser,
		HideWaitingApprovalRow:  true,
		HideCompletedRow:        true,
		HideFailedRow:           true,
		ToolOutputPanels:        true,
		ToolPanelExpanded:       b.toolPanelExpanded,
		ToolPanelFullOutput:     b.toolPanelFullOutput,
		ScriptPreviews:          &b.scriptPreviews,
		ToolPanelRows:           b.renderToolPanelRows,
		ExplorationExpanded:     b.explorationExpanded,
		StableExplorationPrep:   b.explorationProjection.reconcile,
		StableExplorationRows:   b.stableExplorationRows,
		ToolPanelScrollState:    b.toolPanelScrollState,
		ReasoningExpanded:       b.reasoningExpanded,
		AgentMessageExpanded:    b.agentMessageExpanded,
		AgentMessageTargetLinks: true,
		SubagentOutputLinks:     true,
	}
}

func (b *MainACPTurnBlock) Render(ctx BlockRenderContext) []RenderedRow {
	if b == nil {
		return nil
	}
	return b.renderRows(ctx, nil)
}

func (b *MainACPTurnBlock) renderRows(ctx BlockRenderContext, assistantStart *int) []RenderedRow {
	opts := b.transcriptRenderOptions()
	opts.AssistantStart = assistantStart
	rows := renderACPTranscriptRows(b.id, b.Events, b.Status, maxInt(8, ctx.Width), ctx, opts)
	return b.compactHeightBudget.apply(b.id, 0, rows, b.Events, b.Status, ctx)
}

type compactHeightBudgetState struct {
	contextKey          string
	lastRows            int
	lastHadDeferredTail bool
	floorRows           int
}

func (s *compactHeightBudgetState) apply(blockID string, prefixRows int, rows []RenderedRow, events []SubagentEvent, status string, ctx BlockRenderContext) []RenderedRow {
	if s == nil {
		return rows
	}
	contextKey := compactHeightBudgetContextKey(ctx)
	if s.contextKey != contextKey {
		*s = compactHeightBudgetState{contextKey: contextKey}
	}
	rowCount := prefixRows + len(rows)
	terminal := isTerminalACPTranscriptStatus(status)
	hadDeferredTail := hasDeferredLiveTailCompactStage(events, status)
	switch {
	case terminal:
		s.floorRows = 0
	case s.lastHadDeferredTail && !hadDeferredTail && s.lastRows > rowCount:
		s.floorRows = minInt(s.lastRows, rowCount+compactHeightBudgetMaxRows(ctx))
	case hadDeferredTail:
		s.floorRows = 0
	case s.floorRows <= rowCount:
		s.floorRows = 0
	}
	if s.floorRows > rowCount {
		s.floorRows = minInt(s.floorRows, rowCount+compactHeightBudgetMaxRows(ctx))
	}
	if !terminal && s.floorRows > rowCount {
		rows = appendCompactHeightBudgetSpacerRows(rows, blockID, s.floorRows-rowCount)
	}
	s.lastRows = rowCount
	s.lastHadDeferredTail = hadDeferredTail
	return rows
}

func compactHeightBudgetContextKey(ctx BlockRenderContext) string {
	return strings.Join([]string{
		strconv.Itoa(ctx.Width),
		strconv.Itoa(ctx.TermWidth),
		ctx.renderThemeKey(),
	}, "|")
}

func compactHeightBudgetMaxRows(ctx BlockRenderContext) int {
	if ctx.Height > 0 {
		return maxInt(1, ctx.Height/2)
	}
	return 4
}

func appendCompactHeightBudgetSpacerRows(rows []RenderedRow, blockID string, count int) []RenderedRow {
	for i := 0; i < count; i++ {
		rows = append(rows, PlainRow(blockID, ""))
	}
	return rows
}

func (s compactHeightBudgetState) heightSensitive() bool {
	return s.floorRows > 0
}

func hasDeferredLiveTailCompactStage(events []SubagentEvent, status string) bool {
	if isTerminalACPTranscriptStatus(status) {
		return false
	}
	for i := range events {
		if liveTailHasPotentialDeferredCompactStage(events, i, status) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ParticipantTurnBlock — inline external-agent turn inside the main transcript.
// ---------------------------------------------------------------------------

type ParticipantTurnBlock struct {
	// ChildPane excludes detached workspace blocks from main history folding.
	ChildPane             bool
	Historical            bool
	id                    string
	SessionID             string
	ParticipantID         string
	Actor                 string
	Status                string
	StartedAt             time.Time
	EndedAt               time.Time
	Events                []SubagentEvent
	ExpandedTools         map[string]bool
	ExpandedToolOutput    map[string]bool
	ToolPanelScroll       map[string]toolPanelScrollState
	ExpandedThought       map[string]bool
	ExpandedExplore       map[string]bool
	ExpandedAgentMessages map[string]bool
	explorationProjection explorationProjectionState
	scriptPreviews        scriptPreviews
	toolPanelRenderCache  map[string]toolOutputRenderCache
	toolEventIndex        map[string]int
	compactHeightBudget   compactHeightBudgetState
	narrativeStream       narrativeStreamState
}

func NewParticipantTurnBlock(sessionID, actor string) *ParticipantTurnBlock {
	actor = participantActorDisplayName(actor)
	return &ParticipantTurnBlock{
		id:             nextBlockID(),
		SessionID:      strings.TrimSpace(sessionID),
		Actor:          actor,
		Status:         "running",
		StartedAt:      time.Now(),
		toolEventIndex: map[string]int{},
	}
}

func participantActorDisplayName(actor string) string {
	actor = strings.TrimSpace(actor)
	if strings.HasPrefix(actor, "@") {
		return "/" + strings.TrimPrefix(actor, "@")
	}
	return actor
}

func (b *ParticipantTurnBlock) BlockID() string { return b.id }
func (b *ParticipantTurnBlock) Kind() BlockKind { return BlockParticipantTurn }

func (b *ParticipantTurnBlock) UpdateTool(callID, name, args, output string, final bool, err bool) {
	b.UpdateToolWithMeta(callID, name, args, output, final, err, ToolUpdateMeta{})
}

func (b *ParticipantTurnBlock) UpdateToolWithMeta(callID, name, args, output string, final bool, err bool, meta ToolUpdateMeta) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	eventCount := len(b.Events)
	events, _, collapse := applyToolEventUpdate(b.Events, toolEventUpdate{
		CallID: callID,
		Name:   name,
		Args:   args,
		Output: output,
		Final:  final,
		Err:    err,
		Meta:   meta,
	}, b.toolEventIndex)
	b.Events = events
	if len(b.Events) > eventCount {
		b.advanceNarrativeBoundary()
	}
	if collapse {
		if _, chosen := b.ExpandedTools[strings.TrimSpace(callID)]; !chosen {
			b.setToolPanelExpanded(strings.TrimSpace(callID), false)
		}
	}
}

func (b *ParticipantTurnBlock) UpdatePlan(entries []planEntryState) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	if n := len(b.Events); n > 0 && b.Events[n-1].Kind == SEPlan {
		b.Events[n-1].PlanEntries = entries
		return
	}
	b.Events = append(b.Events, SubagentEvent{
		Kind:        SEPlan,
		PlanEntries: entries,
	})
	b.advanceNarrativeBoundary()
}

func (b *ParticipantTurnBlock) AddAgentCommunication(event SubagentEvent) {
	if b == nil || event.Kind != SEAgentCommunication {
		return
	}
	if patchAgentCommunicationEvents(b.Events, event) {
		return
	}
	if !event.communicationReplacement && (strings.TrimSpace(event.Text) == "" || subagentEventsContainAgentCommunication(b.Events, event)) {
		return
	}
	b.clearTransientRetryNotice()
	closeLatestReasoningTiming(b.Events, event.StartedAt)
	b.Events = append(b.Events, event)
	b.advanceNarrativeBoundary()
}

func subagentEventsContainAgentCommunication(events []SubagentEvent, incoming SubagentEvent) bool {
	for _, event := range events {
		if event.Kind != SEAgentCommunication {
			continue
		}
		if incoming.MessageID != "" && event.MessageID == incoming.MessageID {
			return true
		}
		if incoming.SourceProjectionID != "" && event.SourceProjectionID == incoming.SourceProjectionID {
			return true
		}
		if incoming.SourceProjectionID == "" && incoming.SourceEventID != "" && event.SourceEventID == incoming.SourceEventID {
			return true
		}
	}
	return false
}

func (b *ParticipantTurnBlock) SetStatus(state string, approvalTool string, approvalCommand string, occurredAt time.Time) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	b.Status = strings.ToLower(strings.TrimSpace(state))
	collapseTools := false
	switch b.Status {
	case "completed", "failed", "interrupted", "cancelled", "canceled", "terminated":
		b.closeNarrativeStream()
		if b.EndedAt.IsZero() {
			collapseTools = true
			if !occurredAt.IsZero() {
				b.EndedAt = occurredAt
			} else {
				b.EndedAt = time.Now()
			}
		}
	default:
		b.EndedAt = time.Time{}
	}
	if collapseTools {
		b.collapseAllToolPanels()
	}
	if !strings.EqualFold(b.Status, "waiting_approval") {
		return
	}
	if n := len(b.Events); n > 0 && b.Events[n-1].Kind == SEApproval {
		b.Events[n-1].ApprovalTool = strings.TrimSpace(approvalTool)
		b.Events[n-1].ApprovalCommand = strings.TrimSpace(approvalCommand)
		return
	}
	b.Events = append(b.Events, SubagentEvent{
		Kind:            SEApproval,
		ApprovalTool:    strings.TrimSpace(approvalTool),
		ApprovalCommand: strings.TrimSpace(approvalCommand),
	})
	b.advanceNarrativeBoundary()
}

func (b *ParticipantTurnBlock) AddApprovalReviewEvent(callID, tool, command, status, text string) {
	if b == nil {
		return
	}
	b.clearTransientRetryNotice()
	var insertedAt int
	b.Events, _, insertedAt = addApprovalReviewSubagentEvent(b.Events, callID, tool, command, status, text)
	if insertedAt == len(b.Events)-1 {
		b.advanceNarrativeBoundary()
	}
}

func (b *ParticipantTurnBlock) transcriptRenderOptions() acpTranscriptRenderOptions {
	return acpTranscriptRenderOptions{
		UseStatusPlaceholder:   true,
		PlaceholderAsMeta:      true,
		HideWaitingApprovalRow: true,
		HideCompletedRow:       true,
		ToolOutputPanels:       true,
		ToolPanelExpanded:      b.toolPanelExpanded,
		ToolPanelFullOutput:    b.toolPanelFullOutput,
		ScriptPreviews:         &b.scriptPreviews,
		ToolPanelRows:          b.renderToolPanelRows,
		ExplorationExpanded:    b.explorationExpanded,
		StableExplorationPrep:  b.explorationProjection.reconcile,
		StableExplorationRows:  b.stableExplorationRows,
		ToolPanelScrollState:   b.toolPanelScrollState,
		ReasoningExpanded:      b.reasoningExpanded,
		AgentMessageExpanded:   b.agentMessageExpanded,
	}
}

func (b *ParticipantTurnBlock) Render(ctx BlockRenderContext) []RenderedRow {
	if b == nil {
		return nil
	}
	bodyRows := renderACPTranscriptRows(b.id, b.Events, b.Status, maxInt(8, ctx.Width), ctx, b.transcriptRenderOptions())
	if len(bodyRows) == 0 && participantTurnIsTerminal(b.Status) && strings.TrimSpace(b.Actor) == "" {
		return nil
	}
	rows := append([]RenderedRow(nil), bodyRows...)
	rows = b.compactHeightBudget.apply(b.id, 0, rows, b.Events, b.Status, ctx)
	if footer := renderParticipantTurnFooter(b, ctx); strings.TrimSpace(ansi.Strip(footer)) != "" {
		rows = append(rows, StyledRow(b.id, footer))
	}
	return rows
}

// ---------------------------------------------------------------------------
// DividerBlock — turn separator.
// ---------------------------------------------------------------------------

type DividerBlock struct {
	id    string
	Label string
	Text  string // legacy pre-rendered divider text
}

func NewDividerBlock(label string) *DividerBlock {
	return &DividerBlock{id: nextBlockID(), Label: strings.TrimSpace(label)}
}

func (b *DividerBlock) BlockID() string { return b.id }
func (b *DividerBlock) Kind() BlockKind { return BlockDivider }
func (b *DividerBlock) Render(ctx BlockRenderContext) []RenderedRow {
	label := strings.TrimSpace(b.Label)
	if label == "" && strings.TrimSpace(b.Text) != "" {
		label = strings.TrimSpace(ansi.Strip(b.Text))
	}
	plain := centeredDivider(maxInt(12, ctx.Width), label)
	styled := ctx.Theme.HelpHintTextStyle().Render(plain)
	return []RenderedRow{{
		Styled:     styled,
		Plain:      plain,
		BlockID:    b.id,
		PreWrapped: true,
	}}
}

func narrativeLinePrefixes(lineStyle tuikit.LineStyle) (string, string) {
	switch lineStyle {
	case tuikit.LineStyleAssistant:
		return "· ", "  "
	case tuikit.LineStyleReasoning:
		return "› ", "  "
	default:
		return "", ""
	}
}

func shouldRenderToolEvent(ev SubagentEvent) bool {
	if ev.Kind != SEToolCall {
		return true
	}
	if !ev.Done || ev.Err || ev.desktopWorld != nil {
		return true
	}
	if !renderableTextHasContent(ev.Output) || strings.EqualFold(strings.TrimSpace(ev.Output), "completed") {
		return false
	}
	return true
}

func visibleNarrativeEvents(events []SubagentEvent, status string) []SubagentEvent {
	if len(events) == 0 {
		return nil
	}
	hidePlan := strings.EqualFold(strings.TrimSpace(status), "waiting_approval") && hasApprovalEvent(events)
	out := make([]SubagentEvent, 0, len(events))
	reviews := make(map[string]SubagentEvent)
	for _, ev := range events {
		if ev.Kind == SEApproval && ev.CallID != "" {
			reviews[ev.CallID] = ev
		}
	}
	for i, ev := range events {
		if ev.Kind == SEToolCall {
			ev.ApprovalStatus = ""
			if review, ok := reviews[ev.CallID]; ok {
				ev.ApprovalStatus = firstNonEmpty(review.ApprovalStatus, "reviewed")
				if ev.desktopWorld != nil && ev.desktopWorld.search {
					ev.ApprovalText = review.ApprovalText
				}
			}
		}
		// Defense for replayed or legacy snapshots that may already contain a
		// whitespace-only narrative event. New live streams are guarded by
		// narrativeStreamState before events are appended.
		if activeNarrativeEventKind(ev.Kind) && !renderableTextHasContent(ev.Text) {
			continue
		}
		if ev.Kind == SEReasoning && !shouldRenderReasoningEvent(events, i, status) {
			continue
		}
		if hidePlan && ev.Kind == SEPlan {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func addApprovalReviewSubagentEvent(events []SubagentEvent, callID, tool, command, status, text string) ([]SubagentEvent, bool, int) {
	review := SubagentEvent{
		Kind:            SEApproval,
		CallID:          strings.TrimSpace(callID),
		ApprovalTool:    strings.TrimSpace(tool),
		ApprovalCommand: strings.TrimSpace(command),
		ApprovalStatus:  strings.TrimSpace(status),
		ApprovalText:    strings.TrimSpace(text),
	}
	if review.CallID != "" {
		for i := range events {
			if events[i].Kind != SEApproval || strings.TrimSpace(events[i].CallID) != review.CallID {
				continue
			}
			mergeApprovalReviewEvent(&events[i], review)
			events, _ = relocateApprovalReviewEventsAfterTool(events, review.CallID)
			return events, true, -1
		}
		if toolIdx := latestToolEventIndexForCallID(events, review.CallID); toolIdx >= 0 {
			insertAt := approvalReviewInsertIndex(events, toolIdx, review.CallID)
			return insertSubagentEvent(events, insertAt, review), true, insertAt
		}
	}
	return append(events, review), true, len(events)
}

func mergeApprovalReviewEvent(target *SubagentEvent, review SubagentEvent) {
	if target == nil {
		return
	}
	target.Kind = SEApproval
	if review.CallID != "" {
		target.CallID = review.CallID
	}
	if review.ApprovalTool != "" {
		target.ApprovalTool = review.ApprovalTool
	}
	if review.ApprovalCommand != "" {
		target.ApprovalCommand = review.ApprovalCommand
	}
	if review.ApprovalStatus != "" {
		target.ApprovalStatus = review.ApprovalStatus
	}
	if review.ApprovalText != "" {
		target.ApprovalText = review.ApprovalText
	}
}

func relocateApprovalReviewEventsAfterTool(events []SubagentEvent, callID string) ([]SubagentEvent, bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return events, false
	}
	toolIdx := latestToolEventIndexForCallID(events, callID)
	if toolIdx < 0 {
		return events, false
	}
	changed := false
	for {
		insertIdx := approvalReviewInsertIndex(events, toolIdx, callID)
		moveIdx := -1
		for i, ev := range events {
			if ev.Kind != SEApproval || strings.TrimSpace(ev.CallID) != callID {
				continue
			}
			if i > toolIdx && i < insertIdx {
				continue
			}
			moveIdx = i
			break
		}
		if moveIdx < 0 {
			return events, changed
		}
		review := events[moveIdx]
		events = append(events[:moveIdx], events[moveIdx+1:]...)
		if moveIdx < toolIdx {
			toolIdx--
		}
		insertIdx = approvalReviewInsertIndex(events, toolIdx, callID)
		events = insertSubagentEvent(events, insertIdx, review)
		changed = true
	}
}

func approvalReviewInsertIndex(events []SubagentEvent, toolIdx int, callID string) int {
	insertIdx := toolIdx + 1
	for insertIdx < len(events) {
		ev := events[insertIdx]
		if ev.Kind != SEApproval || strings.TrimSpace(ev.CallID) != callID {
			break
		}
		insertIdx++
	}
	return insertIdx
}

func insertSubagentEvent(events []SubagentEvent, idx int, ev SubagentEvent) []SubagentEvent {
	if idx < 0 || idx > len(events) {
		idx = len(events)
	}
	events = append(events, SubagentEvent{})
	copy(events[idx+1:], events[idx:])
	events[idx] = ev
	return events
}

func latestToolEventIndexForCallID(events []SubagentEvent, callID string) int {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return -1
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == SEToolCall && strings.TrimSpace(events[i].CallID) == callID {
			return i
		}
	}
	return -1
}

func hasApprovalEvent(events []SubagentEvent) bool {
	for _, ev := range events {
		if ev.Kind == SEApproval {
			return true
		}
	}
	return false
}

func shouldRenderReasoningEvent(events []SubagentEvent, idx int, _ string) bool {
	if idx < 0 || idx >= len(events) {
		return false
	}
	ev := events[idx]
	return ev.Kind == SEReasoning && renderableTextHasContent(ev.Text)
}
