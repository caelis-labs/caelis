package tuiapp

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/internal/controlprompt"
)

// ---------------------------------------------------------------------------
// Command palette
// ---------------------------------------------------------------------------

func (m *Model) togglePalette() {
	m.showPalette = !m.showPalette
	m.paletteAnimating = !m.noAnimation
	if m.showPalette {
		m.palette.ResetSelected()
		if m.paletteAnimLines < 0 {
			m.paletteAnimLines = 0
		}
	}
	if m.noAnimation {
		m.paletteAnimLines = m.paletteAnimationTarget()
	}
}

func (m *Model) paletteAnimationCmd() tea.Cmd {
	if m == nil || m.noAnimation {
		return nil
	}
	return animatePaletteCmd()
}

func (m *Model) handlePaletteKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case key.Matches(msg, m.keys.Back):
		m.showPalette = false
		m.paletteAnimating = !m.noAnimation
		if m.noAnimation {
			m.paletteAnimLines = 0
			return nil
		}
		return m.paletteAnimationCmd()
	case key.Matches(msg, m.keys.Accept):
		item, ok := m.palette.SelectedItem().(commandItem)
		if ok {
			m.cancelClipboardPaste()
			m.textarea.SetValue("/" + item.name)
			m.textarea.CursorEnd()
			m.adjustTextareaHeight()
			m.syncInputFromTextarea()
			m.refreshSlashCommands()
		}
		m.showPalette = false
		m.paletteAnimating = !m.noAnimation
		if m.noAnimation {
			m.paletteAnimLines = 0
			return nil
		}
		return m.paletteAnimationCmd()
	}
	var cmd tea.Cmd
	m.palette, cmd = m.palette.Update(msg)
	return cmd
}

func (m *Model) requestCompletionRefresh() tea.Cmd {
	if m == nil {
		return nil
	}
	m.completionRefreshSeq++
	seq := m.completionRefreshSeq
	return tea.Tick(completionRefreshDebounce, func(time.Time) tea.Msg {
		return completionRefreshMsg{seq: seq}
	})
}

func (m *Model) handleCompletionRefreshMsg(msg completionRefreshMsg) (tea.Model, tea.Cmd) {
	if m == nil || msg.seq != m.completionRefreshSeq {
		return m, nil
	}
	return m, m.refreshCompletionOverlaysNow()
}

func (m *Model) refreshCompletionOverlaysBeforeAccept(msg tea.KeyMsg) {
	if m == nil || (!key.Matches(msg, m.keys.Accept) && !key.Matches(msg, m.keys.Complete)) {
		return
	}
	switch {
	case len(m.mentionCandidates) > 0:
		m.dropStaleMentionCandidates()
	case !m.turnRunning() && m.slashArgActive:
		// A complete plugin action can end argument completion before the
		// debounced refresh has had a chance to close the previous picker.
		if m.slashArgCommand == "plugin" && !m.isWizardActive() && !m.syncSlashInputOverlayState() {
			return
		}
		m.dropStaleSlashArgCandidates()
	case len(m.slashCandidates) > 0:
		m.refreshSlashCommands()
	}
}

func (m *Model) refreshCompletionOverlaysNow() tea.Cmd {
	mentionCmd := m.requestMentionCompletion(0)
	var slashArgCmd tea.Cmd
	if !m.turnRunning() {
		if !m.isWizardActive() {
			m.syncSlashInputOverlayState()
		}
		if m.slashArgActive && !m.mentionRequestPending && len(m.mentionCandidates) == 0 {
			slashArgCmd = m.requestCurrentSlashArgCompletion()
		}
	}
	m.refreshSlashCommands()
	return tea.Batch(mentionCmd, slashArgCmd, m.requestSlashSkillCatalog())
}

// ---------------------------------------------------------------------------
// @ File completion
// ---------------------------------------------------------------------------

const (
	completionCandidateFetchLimit = 50
	completionCandidateMaxLimit   = 1000
	completionOverlayVisibleItems = 8
)

func (m *Model) clearMention() {
	m.cancelMentionRequest()
	m.resetMentionCandidates()
}

func (m *Model) resetMentionCandidates() {
	m.mentionQuery = ""
	m.mentionPrefix = ""
	m.mentionCandidates = nil
	m.mentionIndex = 0
	m.mentionStart = 0
	m.mentionEnd = 0
	m.mentionLimit = 0
}

func (m *Model) cancelMentionRequest() {
	if m.mentionRequestCancel != nil {
		m.mentionRequestCancel()
	}
	m.mentionRequestCancel = nil
	m.mentionRequestPending = false
	m.mentionRequestQuery = ""
	m.mentionRequestPrefix = ""
	m.mentionRequestLimit = 0
	m.mentionRequestSeq++
}

func (m *Model) requestMentionCompletion(limit int, advanceOpt ...bool) tea.Cmd {
	if m == nil || m.cfg.FileComplete == nil {
		return nil
	}
	_, _, query, prefix, ok := mentionQueryAtCursorWithPrefix(m.input, m.cursor)
	if !ok || prefix != "@" {
		m.clearMention()
		return nil
	}
	limit = nextCompletionRefreshLimit(limit, m.mentionLimit, query == m.mentionQuery && prefix == m.mentionPrefix)
	advanceAfterLoad := len(advanceOpt) > 0 && advanceOpt[0]
	if m.mentionRequestPending && query == m.mentionRequestQuery && prefix == m.mentionRequestPrefix && limit == m.mentionRequestLimit {
		return nil
	}
	m.cancelMentionRequest()
	if query != m.mentionQuery || prefix != m.mentionPrefix {
		m.resetMentionCandidates()
	}
	requestCtx, cancel := context.WithCancel(contextOrBackground(m.cfg.Context))
	m.mentionRequestSeq++
	seq := m.mentionRequestSeq
	m.mentionRequestQuery = query
	m.mentionRequestPrefix = prefix
	m.mentionRequestLimit = limit
	m.mentionRequestPending = true
	m.mentionRequestCancel = cancel
	complete := m.cfg.FileComplete
	return func() tea.Msg {
		started := time.Now()
		candidates, err := complete(requestCtx, query, limit)
		return mentionCompletionResultMsg{
			seq: seq, query: query, prefix: prefix, limit: limit,
			advanceAfterLoad: advanceAfterLoad,
			candidates:       append([]CompletionCandidate(nil), candidates...),
			err:              err, latency: time.Since(started),
		}
	}
}

func (m *Model) handleMentionCompletionResultMsg(msg mentionCompletionResultMsg) (tea.Model, tea.Cmd) {
	if m == nil || msg.seq != m.mentionRequestSeq || !m.mentionRequestPending {
		return m, nil
	}
	cancel := m.mentionRequestCancel
	m.mentionRequestCancel = nil
	m.mentionRequestPending = false
	if cancel != nil {
		cancel()
	}
	m.diag.LastMentionLatency = msg.latency
	start, end, query, prefix, ok := mentionQueryAtCursorWithPrefix(m.input, m.cursor)
	if !ok || query != msg.query || prefix != msg.prefix {
		return m, nil
	}
	previousQuery := m.mentionQuery
	previousPrefix := m.mentionPrefix
	previousCandidates := m.mentionCandidates
	previousIndex := m.mentionIndex
	previousLimit := m.mentionLimit
	previousLen := len(previousCandidates)
	previousSelected := CompletionCandidate{}
	if m.mentionIndex >= 0 && m.mentionIndex < len(m.mentionCandidates) {
		previousSelected = m.mentionCandidates[m.mentionIndex]
	}
	m.resetMentionCandidates()
	m.mentionQuery = query
	m.mentionPrefix = prefix
	m.mentionStart = start
	m.mentionEnd = end
	m.mentionLimit = msg.limit
	if msg.err != nil || len(msg.candidates) == 0 {
		if msg.advanceAfterLoad && previousQuery == query && previousPrefix == prefix && previousLen > 0 {
			m.mentionCandidates = previousCandidates
			m.mentionIndex = previousIndex
			if msg.err != nil {
				m.mentionLimit = previousLimit
			}
		}
		return m, nil
	}
	m.mentionCandidates = append([]CompletionCandidate(nil), msg.candidates...)
	if msg.advanceAfterLoad && previousQuery == query && previousPrefix == prefix && len(msg.candidates) > previousLen {
		m.mentionIndex = previousLen
	} else {
		m.mentionIndex = preservedCompletionIndex(previousQuery, query, previousPrefix, prefix, previousSelected, msg.candidates)
	}
	return m, nil
}

func (m *Model) hasMentionCompletionTarget() bool {
	if m == nil || m.cfg.FileComplete == nil {
		return false
	}
	_, _, _, prefix, ok := mentionQueryAtCursorWithPrefix(m.input, m.cursor)
	return ok && prefix == "@"
}

func (m *Model) mentionCompletionNeedsResolution() bool {
	if !m.hasMentionCompletionTarget() {
		return false
	}
	_, _, query, prefix, _ := mentionQueryAtCursorWithPrefix(m.input, m.cursor)
	if m.mentionRequestPending {
		return query == m.mentionRequestQuery && prefix == m.mentionRequestPrefix
	}
	return query != m.mentionQuery || prefix != m.mentionPrefix
}

func (m *Model) dropStaleMentionCandidates() {
	_, _, query, prefix, ok := mentionQueryAtCursorWithPrefix(m.input, m.cursor)
	if !ok || query != m.mentionQuery || prefix != m.mentionPrefix {
		if m.mentionRequestPending && (!ok || query != m.mentionRequestQuery || prefix != m.mentionRequestPrefix) {
			m.cancelMentionRequest()
		}
		m.resetMentionCandidates()
	}
}

func (m *Model) applyMentionCompletion() {
	if len(m.mentionCandidates) == 0 {
		return
	}
	prefix := m.mentionPrefix
	if prefix == "" {
		prefix = "@"
	}
	choice := prefix + strings.TrimSpace(m.mentionCandidates[m.mentionIndex].Value)
	replaced, nextCursor := replaceRuneSpan(m.input, m.mentionStart, m.mentionEnd, choice)
	m.input = replaced
	m.cursor = nextCursor
	if m.cursor == len(m.input) {
		m.input = append(m.input, ' ')
		m.cursor++
	}
	m.clearMention()
}

func (m *Model) handleMentionKey(msg tea.KeyMsg) (bool, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.Back):
		m.clearMention()
		return true, nil
	case key.Matches(msg, m.keys.ChoosePrev):
		if len(m.mentionCandidates) > 0 {
			return true, m.moveActiveCompletionSelection(-1, true)
		}
		return true, nil
	case key.Matches(msg, m.keys.ChooseNext):
		if len(m.mentionCandidates) > 0 {
			return true, m.moveActiveCompletionSelection(1, true)
		}
		return true, nil
	case key.Matches(msg, m.keys.Accept), key.Matches(msg, m.keys.Complete):
		if len(m.mentionCandidates) == 0 {
			return true, m.requestMentionCompletion(0)
		}
		m.applyMentionCompletion()
		m.syncTextareaFromInput()
		return true, nil
	default:
		return false, nil
	}
}

func (m *Model) loadMoreMentionCandidates() tea.Cmd {
	oldLen := len(m.mentionCandidates)
	if !shouldLoadMoreCompletionCandidates(oldLen, m.mentionLimit) {
		return nil
	}
	limit := nextCompletionPageLimit(m.mentionLimit, oldLen)
	if limit <= m.mentionLimit {
		return nil
	}
	return m.requestMentionCompletion(limit, true)
}

func (m *Model) clearInputOverlays() {
	m.clearMention()
	m.clearSlashArg()
	m.clearSlashCompletion()
	if m.showPalette {
		m.showPalette = false
	}
}

func filterSlashArgCandidates(command, query string, candidates []SlashArgCandidate) []SlashArgCandidate {
	if len(candidates) == 0 {
		return nil
	}
	filtered := make([]SlashArgCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if slashArgCandidateMatchesQuery(command, query, candidate) {
			filtered = append(filtered, candidate)
		}
	}
	return filtered
}

func slashArgCandidateMatchesQuery(command, query string, candidate SlashArgCandidate) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	// Configured models support substring search across their label and public
	// selector. Other completion steps retain their argument-prefix semantics.
	if command == "disconnect-models" {
		return strings.Contains(strings.ToLower(candidate.Value), query) ||
			strings.Contains(strings.ToLower(candidate.Display), query) ||
			strings.Contains(strings.ToLower(candidate.Detail), query)
	}
	if candidate.ModelSelection != nil {
		return strings.Contains(strings.ToLower(candidate.Value), query) || strings.Contains(strings.ToLower(candidate.Display), query)
	}
	values := []string{candidate.Value, candidate.Display, candidate.Detail}
	if _, local, ok := strings.Cut(strings.TrimSpace(candidate.Value), ":"); ok {
		values = append(values, local)
	}
	return candidateMatchesPrefix(query, values...)
}

func preservedCompletionIndex(previousQuery string, query string, previousPrefix string, prefix string, previousSelected CompletionCandidate, candidates []CompletionCandidate) int {
	if len(candidates) == 0 {
		return 0
	}
	if previousQuery != query || previousPrefix != prefix {
		return 0
	}
	selectedKey := completionCandidateStableKey(previousSelected)
	if selectedKey == "" {
		return 0
	}
	for i, candidate := range candidates {
		if completionCandidateStableKey(candidate) == selectedKey {
			return i
		}
	}
	return 0
}

func nextCompletionRefreshLimit(requested int, previous int, sameQuery bool) int {
	if requested <= 0 {
		requested = completionCandidateFetchLimit
		if sameQuery && previous > requested {
			requested = previous
		}
	}
	if requested > completionCandidateMaxLimit {
		return completionCandidateMaxLimit
	}
	return requested
}

func shouldLoadMoreCompletionCandidates(loaded int, limit int) bool {
	return loaded > 0 && limit > 0 && loaded >= limit && limit < completionCandidateMaxLimit
}

func nextCompletionPageLimit(limit int, loaded int) int {
	next := maxInt(limit, loaded) + completionCandidateFetchLimit
	if next > completionCandidateMaxLimit {
		return completionCandidateMaxLimit
	}
	return next
}

func completionWindowRange(index int, total int, visible int) (int, int) {
	if total <= 0 || visible <= 0 {
		return 0, 0
	}
	if visible > total {
		visible = total
	}
	if index < 0 {
		index = 0
	}
	if index >= total {
		index = total - 1
	}
	start := 0
	if index >= visible {
		start = index - visible + 1
	}
	maxStart := maxInt(0, total-visible)
	if start > maxStart {
		start = maxStart
	}
	return start, minInt(total, start+visible)
}

func completionCandidateStableKey(candidate CompletionCandidate) string {
	parts := []string{
		strings.TrimSpace(candidate.Value),
		strings.TrimSpace(candidate.Display),
		strings.TrimSpace(candidate.Path),
	}
	if parts[0] == "" && parts[1] == "" && parts[2] == "" {
		return ""
	}
	for i, part := range parts {
		parts[i] = strings.ToLower(part)
	}
	return strings.Join(parts, "\x00")
}

func (m *Model) setInputText(text string) {
	m.cancelClipboardPaste()
	m.input = []rune(text)
	m.cursor = len(m.input)
	m.clearInputAttachments()
	if m.cfg.ClearAttachments != nil {
		m.cfg.ClearAttachments()
	}
}

func (m *Model) recordHistoryEntry(value string, attachments []inputAttachment) {
	entry := strings.TrimSpace(value)
	clonedAttachments := cloneInputAttachments(attachments)
	if entry == "" && len(clonedAttachments) == 0 {
		return
	}
	// Slash commands are control inputs and should not pollute user message history.
	// Expand collapsed pastes so "/help"-only pastes still filter correctly.
	if m.isConfiguredSlashControlLine(strings.TrimSpace(expandComposerText(entry, clonedAttachments))) {
		return
	}
	m.appendInputHistory(entry, clonedAttachments)
}

// appendInputHistory preserves drafts verbatim; submission filtering belongs to recordHistoryEntry.
const (
	inputHistoryMaxEntries = 256
	inputHistoryMaxBytes   = 1 << 20
)

func (m *Model) appendInputHistory(entry string, attachments []inputAttachment) {
	clonedAttachments := cloneInputAttachments(attachments)
	if len(m.history) == 0 || m.history[len(m.history)-1] != entry || !inputAttachmentsEqual(m.historyAttachments[len(m.historyAttachments)-1], clonedAttachments) {
		m.history = append(m.history, boundedInputHistoryText(entry))
		m.historyAttachments = append(m.historyAttachments, clonedAttachments)
	}
	for len(m.history) > inputHistoryMaxEntries || inputHistoryBytes(m.history, m.historyAttachments) > inputHistoryMaxBytes {
		if len(m.history) == 0 {
			break
		}
		m.history = m.history[1:]
		m.historyAttachments = m.historyAttachments[1:]
	}
}

func boundedInputHistoryText(text string) string {
	const maxEntryBytes = inputHistoryMaxBytes
	if len([]byte(text)) <= maxEntryBytes {
		return text
	}
	raw := []byte(text)
	start := len(raw) - maxEntryBytes
	for start < len(raw) && !utf8.RuneStart(raw[start]) {
		start++
	}
	return "[Earlier input omitted]\n" + string(raw[start:])
}

func inputHistoryBytes(history []string, attachments [][]inputAttachment) int {
	total := 0
	for i, entry := range history {
		total += len([]byte(entry))
		if i < len(attachments) {
			for _, attachment := range attachments[i] {
				total += len([]byte(attachment.Name)) + len([]byte(attachment.Content)) + 32
			}
		}
	}
	return total
}

func (m *Model) isConfiguredSlashControlLine(line string) bool {
	name := slashCommandName(line)
	if name == "" {
		return false
	}
	if !m.isCommandAvailable(name) {
		return false
	}
	_, ok := controlprompt.Lookup(name)
	return ok
}

func (m *Model) isCommandAvailable(name string) bool {
	name = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "/")))
	if name == "" {
		return false
	}
	if len(m.cfg.Commands) == 0 {
		return true
	}
	var aliases []string
	if spec, ok := controlprompt.Lookup(name); ok {
		name, aliases = spec.Name, spec.Aliases
	}
	for _, command := range m.cfg.Commands {
		configured := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(command, "/")))
		if configured == name || slices.Contains(aliases, configured) {
			return true
		}
	}
	return false
}

func slashCommandName(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	name := strings.TrimPrefix(fields[0], "/")
	return strings.ToLower(strings.TrimSpace(name))
}

func inputAttachmentsEqual(left []inputAttachment, right []inputAttachment) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
