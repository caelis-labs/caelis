package tuiapp

import (
	"fmt"
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
	"github.com/charmbracelet/x/ansi"
)

type viewportRenderEntry struct {
	viewportRowCache
	cacheKey     string
	rhythm       viewportRhythmClass
	lineStart    int
	lineCount    int
	layoutWidth  int
	materialized bool
	visible      bool
	compact      bool
}

type viewportRhythmClass string

const (
	viewportRhythmNone      viewportRhythmClass = ""
	viewportRhythmUser      viewportRhythmClass = "user"
	viewportRhythmOperation viewportRhythmClass = "operation"
	viewportRhythmPanel     viewportRhythmClass = "panel"
)

func (m *Model) rebuildViewportRenderCache(ctx BlockRenderContext) {
	oldEntries := make(map[string]viewportRenderEntry, len(m.viewportRenderEntries))
	for _, entry := range m.viewportRenderEntries {
		oldEntries[entry.blockID] = entry
	}

	blocks := m.doc.Blocks()
	compactBlocks := historicalTurnBlocks(blocks)
	contextKey := viewportRenderContextKey(ctx)
	sameContext := m.lastViewportRenderContextKey == contextKey
	nextEntries := make([]viewportRenderEntry, 0, len(blocks))
	m.viewportMaterialized = m.viewportMaterialized[:0]
	for _, block := range blocks {
		compact := compactBlocks[block.BlockID()]
		cached, ok := oldEntries[block.BlockID()]
		if ok && cached.compact == compact && sameContext {
			_, dirty := m.dirtyViewportBlocks[block.BlockID()]
			if !dirty && (!cached.materialized || cached.cacheKey == viewportEntryRenderKey(block, ctx, compact)) {
				if cached.materialized {
					m.viewportMaterialized = append(m.viewportMaterialized, len(nextEntries))
				}
				nextEntries = append(nextEntries, cached)
				continue
			}
		}
		var count int
		if ok && cached.compact == compact && cached.lineCount > 0 {
			count = max(1, cached.lineCount*max(1, cached.layoutWidth)/max(1, ctx.Width))
		} else if compact {
			count = historicalTurnRowHint(block, ctx.Width)
		} else {
			count = estimatedViewportBlockLines(block, ctx.Width)
		}
		nextEntries = append(nextEntries, viewportRenderEntry{
			viewportRowCache: viewportRowCache{blockID: block.BlockID()},
			rhythm:           viewportRhythmForBlock(block),
			lineCount:        count, layoutWidth: ctx.Width, visible: count > 0, compact: compact,
		})
	}
	m.viewportRenderEntries = nextEntries
	m.viewportDocument = m.doc
	m.viewportDocumentRevision = m.doc.revision
	m.indexViewportEntries()
}

// Dirtying a previous Turn and appending a new user block can happen
// together. Incremental updates are valid only for the same block sequence.
func (m *Model) viewportEntryOrderMatchesDocument() bool {
	return m != nil && m.doc != nil && m.viewportDocument == m.doc &&
		m.viewportDocumentRevision == m.doc.revision && len(m.viewportRenderEntries) == m.doc.Len()
}

func (m *Model) viewportRenderCacheMatchesDocument(ctx BlockRenderContext) bool {
	if !m.viewportEntryOrderMatchesDocument() {
		return false
	}
	for _, i := range m.viewportMaterialized {
		entry := m.viewportRenderEntries[i]
		if entry.cacheKey != viewportEntryRenderKey(m.doc.Blocks()[i], ctx, entry.compact) {
			return false
		}
	}
	return true
}

func (m *Model) renderViewportEntry(block Block, ctx BlockRenderContext, previous viewportRowCache, compact bool) viewportRenderEntry {
	cacheKey, prefix := viewportBlockRenderKeys(block, ctx)
	var rows viewportRowCache
	if compact {
		cacheKey += "|history"
		m.observeBlockRender(block.Kind())
		rows = m.renderViewportRowCacheFromRows(block, ctx, previous, renderHistoricalTurn(block, ctx))
	} else if b, ok := block.(*MainACPTurnBlock); ok && prefix != "" {
		m.observeBlockRender(block.Kind())
		rows = m.renderAssistantViewportRows(b, ctx, previous, prefix)
	} else {
		rows = m.renderViewportRowCache(block, ctx, previous)
	}
	entry := viewportRenderEntry{
		viewportRowCache: rows, cacheKey: cacheKey, rhythm: viewportRhythmForBlock(block),
		lineCount: len(rows.styledLines), layoutWidth: ctx.Width, materialized: true, compact: compact,
	}
	entry.visible = viewportEntryHasVisibleContent(entry)
	return entry
}

type wrappedViewportRows struct {
	styledLines      []string
	plainLines       []string
	selectionIndents []int
	clickTokens      []string
	altClickTokens   []string
	clickBounds      []clickColumnRange
	// sourceOffsets maps each source row, plus the end, to its wrapped row offset.
	sourceOffsets []int
}

func (m *Model) wrapRenderedRowsForViewport(block Block, rawRows []RenderedRow, wrapWidth int, ctx BlockRenderContext) wrappedViewportRows {
	if wrapWidth <= 0 {
		wrapWidth = 1
	}
	styledLines := make([]string, 0, len(rawRows)+8)
	plainLines := make([]string, 0, len(rawRows)+8)
	selectionIndents := make([]int, 0, len(rawRows)+8)
	clickTokens := make([]string, 0, len(rawRows)+8)
	altClickTokens := make([]string, 0, len(rawRows)+8)
	clickBounds := make([]clickColumnRange, 0, len(rawRows)+8)
	sourceOffsets := make([]int, 0, len(rawRows)+1)

	for _, row := range rawRows {
		sourceOffsets = append(sourceOffsets, len(styledLines))
		styledLine := m.adaptHistoryLineForViewport(row.Styled, wrapWidth)
		plainLine := strings.TrimRight(ansi.Strip(styledLine), " ")
		// Keep a complete, single-line header's existing styles and click
		// bounds. Re-wrapping it repeats shell parsing and syntax highlighting.
		if row.ACPHeader && row.Plain == plainLine && !strings.ContainsAny(plainLine, "\r\n\t") && graphemeWidth(plainLine) <= wrapWidth {
			row.PreWrapped = true
		}
		if isACPTranscriptBlockKind(block.Kind()) && row.ACPHeader && !row.PreWrapped {
			sourcePlain := strings.TrimRight(row.Plain, " ")
			if strings.TrimSpace(sourcePlain) == "" {
				sourcePlain = plainLine
			}
			if wrappedPlain, wrappedStyled, ok := wrapACPTranscriptHeaderForViewport(
				sourcePlain,
				wrapWidth,
				ctx,
				row.acpHeaderMarkTone,
				row.acpHeaderMarkDim,
			); ok {
				styledLines = append(styledLines, wrappedStyled...)
				plainLines = append(plainLines, wrappedPlain...)
				bounds := wrappedClickColumnRanges(row, wrappedPlain)
				for i := range wrappedStyled {
					selectionIndents = append(selectionIndents, row.selectionIndent)
					token, alt := wrappedClickLineTokens(row, bounds[i])
					clickTokens = append(clickTokens, token)
					altClickTokens = append(altClickTokens, alt)
				}
				clickBounds = append(clickBounds, bounds...)
				continue
			}
		}
		if isACPTranscriptBlockKind(block.Kind()) {
			sourcePlain := strings.TrimRight(row.Plain, " ")
			if strings.TrimSpace(sourcePlain) == "" {
				sourcePlain = plainLine
			}
			if wrappedPlain, wrappedStyled, ok := wrapACPTranscriptNarrativeForViewport(sourcePlain, styledLine, wrapWidth, ctx); ok {
				styledLines = append(styledLines, wrappedStyled...)
				plainLines = append(plainLines, wrappedPlain...)
				for range wrappedStyled {
					selectionIndents = append(selectionIndents, row.selectionIndent)
					token, alt := wrappedClickLineTokens(row, clickColumnRange{})
					clickTokens = append(clickTokens, token)
					altClickTokens = append(altClickTokens, alt)
					clickBounds = append(clickBounds, clickColumnRange{})
				}
				continue
			}
		}

		var wrappedStyled string
		var plainParts []string

		if row.PreWrapped {
			if graphemeWidth(plainLine) > wrapWidth {
				wrappedStyled = hardWrapDisplayLine(styledLine, wrapWidth)
				plainParts = normalizeWrappedPlainSegments(graphemeHardWrap(plainLine, wrapWidth))
			} else {
				wrappedStyled = styledLine
				plainParts = []string{plainLine}
			}
		} else {
			wrappedStyled = hardWrapDisplayLine(styledLine, wrapWidth)
			plainParts = normalizeWrappedPlainSegments(graphemeHardWrap(plainLine, wrapWidth))
		}

		if wrappedStyled == "" {
			styledLines = append(styledLines, "")
			plainLines = append(plainLines, "")
			selectionIndents = append(selectionIndents, row.selectionIndent)
			token, alt := wrappedClickLineTokens(row, clickColumnRange{})
			clickTokens = append(clickTokens, token)
			altClickTokens = append(altClickTokens, alt)
			clickBounds = append(clickBounds, clickColumnRange{})
			continue
		}

		sParts := strings.Split(wrappedStyled, "\n")
		if len(plainParts) != len(sParts) {
			plainParts = deriveViewportPlainLines(plainParts[:0], sParts)
		}
		styledLines = append(styledLines, sParts...)
		plainLines = append(plainLines, plainParts...)
		bounds := wrappedClickColumnRanges(row, plainParts)
		for i := range sParts {
			selectionIndents = append(selectionIndents, row.selectionIndent)
			token, alt := wrappedClickLineTokens(row, bounds[i])
			clickTokens = append(clickTokens, token)
			altClickTokens = append(altClickTokens, alt)
		}
		clickBounds = append(clickBounds, bounds...)
	}

	sourceOffsets = append(sourceOffsets, len(styledLines))
	return wrappedViewportRows{
		styledLines:      styledLines,
		plainLines:       plainLines,
		selectionIndents: selectionIndents,
		clickTokens:      clickTokens,
		altClickTokens:   altClickTokens,
		clickBounds:      clickBounds,
		sourceOffsets:    sourceOffsets,
	}
}

func wrappedClickColumnRanges(row RenderedRow, plainParts []string) []clickColumnRange {
	out := make([]clickColumnRange, len(plainParts))
	if !row.boundedClick() {
		return out
	}
	sourceStart := maxInt(0, row.ClickStartCol)
	sourceEnd := maxInt(sourceStart, row.ClickEndCol)
	if len(out) == 1 {
		out[0] = clickColumnRange{start: sourceStart, end: sourceEnd}
		return out
	}
	partOffset := 0
	for i, part := range plainParts {
		partWidth := displayColumns(part)
		partEnd := partOffset + partWidth
		start := maxInt(sourceStart, partOffset)
		end := minInt(sourceEnd, partEnd)
		if end > start {
			out[i] = clickColumnRange{
				start: start - partOffset,
				end:   end - partOffset,
			}
		}
		partOffset = partEnd
	}
	return out
}

// wrappedClickLineTokens resolves the hit targets of one wrapped part of a
// source row. A part that does not carry the row's bounded target keeps only
// the row's own body action, so a continuation line never fires the target that
// the labeled line owns.
func wrappedClickLineTokens(row RenderedRow, bound clickColumnRange) (token string, alt string) {
	if row.boundedClick() && !bound.valid() {
		return firstNonEmpty(strings.TrimSpace(row.ClickTokenAlt), row.ClickToken), ""
	}
	return row.ClickToken, row.ClickTokenAlt
}

func isACPTranscriptBlockKind(kind BlockKind) bool {
	return kind == BlockMainACPTurn || kind == BlockParticipantTurn
}

func wrapACPTranscriptNarrativeForViewport(plain string, styled string, width int, ctx BlockRenderContext) ([]string, []string, bool) {
	if width <= 0 {
		width = 1
	}
	prefix, lineStyle, ok := splitACPTranscriptNarrativePrefix(plain)
	if !ok || strings.TrimSpace(strings.TrimPrefix(plain, prefix)) == "" || graphemeWidth(plain) <= width {
		return nil, nil, false
	}
	continuationPrefix := strings.Repeat(" ", displayColumns(prefix))
	bodyWidth := maxInt(1, width-displayColumns(prefix))
	body := strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(plain, prefix), "\r\n", "\n"), "\r", "\n")
	styledBody := styledACPTranscriptNarrativeBody(styled, displayColumns(prefix), body)
	bodyStyledSegments := wrapStyledACPTranscriptNarrativeBody(styledBody, bodyWidth)
	bodyPlainSegments := deriveViewportPlainLines(nil, bodyStyledSegments)
	plainLines := make([]string, 0, len(bodyPlainSegments))
	styledLines := make([]string, 0, len(bodyStyledSegments))
	prefixStyled := styleACPTranscriptNarrativePrefix(ctx, prefix, lineStyle)
	for i, segment := range bodyStyledSegments {
		linePrefix := prefix
		linePrefixStyled := prefixStyled
		if i > 0 {
			linePrefix = continuationPrefix
			linePrefixStyled = continuationPrefix
		}
		plainLines = append(plainLines, linePrefix+bodyPlainSegments[i])
		styledLines = append(styledLines, linePrefixStyled+segment)
	}
	if len(plainLines) < 2 {
		return nil, nil, false
	}
	return plainLines, styledLines, true
}

func styledACPTranscriptNarrativeBody(styled string, prefixWidth int, fallbackPlain string) string {
	styled = strings.ReplaceAll(strings.ReplaceAll(styled, "\r\n", "\n"), "\r", "\n")
	body := strings.TrimRight(ansi.Cut(styled, prefixWidth, ansi.StringWidth(styled)), " ")
	if strings.TrimSpace(ansi.Strip(body)) != "" {
		return body
	}
	return fallbackPlain
}

func wrapStyledACPTranscriptNarrativeBody(styledBody string, bodyWidth int) []string {
	if bodyWidth <= 0 {
		bodyWidth = 1
	}
	wrapped := ansi.Wrap(styledBody, bodyWidth, " ")
	segments := strings.Split(wrapped, "\n")
	if len(segments) == 0 {
		return []string{styledBody}
	}
	return segments
}

func splitACPTranscriptNarrativePrefix(plain string) (string, tuikit.LineStyle, bool) {
	switch {
	case strings.HasPrefix(plain, "› "):
		return "› ", tuikit.LineStyleReasoning, true
	case strings.HasPrefix(plain, "· "):
		return "· ", tuikit.LineStyleAssistant, true
	default:
		return "", tuikit.LineStyleDefault, false
	}
}

func styleACPTranscriptNarrativePrefix(ctx BlockRenderContext, prefix string, lineStyle tuikit.LineStyle) string {
	switch lineStyle {
	case tuikit.LineStyleReasoning:
		return ctx.Theme.ReasoningStyle().Render(prefix)
	case tuikit.LineStyleAssistant:
		return ctx.Theme.AssistantStyle().Render(prefix)
	default:
		return ctx.Theme.TextStyle().Render(prefix)
	}
}

func wrapACPTranscriptHeaderForViewport(
	plain string,
	width int,
	ctx BlockRenderContext,
	markTone acpHeaderMarkTone,
	markDim bool,
) ([]string, []string, bool) {
	if width <= 0 {
		width = 1
	}
	prefix, detail, ok := splitACPTranscriptHeaderPrefix(plain)
	if !ok || strings.TrimSpace(detail) == "" {
		return nil, nil, false
	}
	verb := strings.TrimSpace(strings.TrimPrefix(prefix, "•"))
	if verb == scriptRunningLabel || verb == scriptRanLabel {
		return wrapACPScriptHeaderForViewport(prefix, detail, width, ctx, markTone, markDim)
	}
	continuationPrefix := strings.Repeat(" ", displayColumns(prefix))
	if acpTranscriptHeaderUsesRailContinuation(verb) {
		continuationPrefix = "  │ "
	}
	firstBodyWidth := maxInt(1, width-displayColumns(prefix))
	continuationBodyWidth := maxInt(1, width-displayColumns(continuationPrefix))
	rawLines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(detail, "\r\n", "\n"), "\r", "\n"), "\n")
	plainLines := make([]string, 0, len(rawLines)+2)
	for i, raw := range rawLines {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		bodyWidth := firstBodyWidth
		if len(plainLines) > 0 || i > 0 {
			bodyWidth = continuationBodyWidth
		}
		segments := graphemeWordWrap(text, bodyWidth)
		for j, segment := range segments {
			if i == 0 && j == 0 {
				plainLines = append(plainLines, prefix+segment)
			} else {
				plainLines = append(plainLines, continuationPrefix+segment)
			}
		}
	}
	if len(plainLines) == 0 {
		return nil, nil, false
	}
	styledLines := make([]string, 0, len(plainLines))
	for i, line := range plainLines {
		if i == 0 {
			styledLines = append(styledLines, styleACPTranscriptHeaderWithMark(ctx, line, markTone, markDim))
			continue
		}
		styledLines = append(styledLines, styleACPTranscriptHeaderContinuation(ctx, verb, continuationPrefix, line))
	}
	return plainLines, styledLines, true
}

func acpTranscriptHeaderUsesRailContinuation(verb string) bool {
	switch strings.ToLower(strings.TrimSpace(verb)) {
	case "ran", "spawned", "sent", "received":
		return true
	default:
		return false
	}
}

func styleACPTranscriptHeaderContinuation(ctx BlockRenderContext, verb string, prefix string, line string) string {
	if prefix != "" && strings.HasPrefix(line, prefix) {
		detail := strings.TrimPrefix(line, prefix)
		styled := ctx.Theme.TranscriptMetaStyle().Render(prefix)
		if strings.EqualFold(strings.TrimSpace(verb), "Ran") {
			return styled + styleShellCommandText(ctx, detail)
		}
		return styled + ctx.Theme.ToolArgsStyle().Render(detail)
	}
	return ctx.Theme.SecondaryTextStyle().Render(line)
}

func splitACPTranscriptHeaderPrefix(plain string) (prefix string, detail string, ok bool) {
	plain = strings.TrimRight(plain, " ")
	if !strings.HasPrefix(plain, "• ") {
		return "", "", false
	}
	rest := strings.TrimPrefix(plain, "• ")
	if label, source, ok := splitScriptHeader(rest); ok {
		return "• " + label + " ", source, true
	}
	verb, detail, found := strings.Cut(rest, " ")
	if !found || strings.TrimSpace(verb) == "" {
		return "", "", false
	}
	return "• " + verb + " ", detail, true
}

func (m *Model) rebuildViewportLineCaches(ctx BlockRenderContext) {
	// The Model owns the flattened rows. Bubbles receives a detached copy.
	// Reserve the complete height once, including the offscreen placeholders.
	total := m.viewportEntriesHeight()
	styledLines := slices.Grow(m.viewportStyledLines[:0], total)
	plainLines := slices.Grow(m.viewportPlainLines[:0], total)
	selectionIndents := slices.Grow(m.viewportSelectionIndents[:0], total)
	blockIDs := slices.Grow(m.viewportBlockIDs[:0], total)
	clickTokens := slices.Grow(m.viewportClickTokens[:0], total)
	altClickTokens := slices.Grow(m.viewportClickAltTokens[:0], total)
	clickBounds := slices.Grow(m.viewportClickBounds[:0], total)
	var prevEntry *viewportRenderEntry
	for i := range m.viewportRenderEntries {
		entry := &m.viewportRenderEntries[i]
		if shouldInsertViewportRhythmGap(prevEntry, entry) {
			styledLines = append(styledLines, "")
			plainLines = append(plainLines, "")
			selectionIndents = append(selectionIndents, 0)
			blockIDs = append(blockIDs, "")
			clickTokens = append(clickTokens, "")
			altClickTokens = append(altClickTokens, "")
			clickBounds = append(clickBounds, clickColumnRange{})
		}
		entry.lineStart = len(styledLines)
		if !entry.materialized {
			n := entry.lineCount
			styledLines = growZeroSlice(styledLines, n)
			plainLines = growZeroSlice(plainLines, n)
			selectionIndents = growZeroSlice(selectionIndents, n)
			blockIDs = growZeroSlice(blockIDs, n)
			clickTokens = growZeroSlice(clickTokens, n)
			altClickTokens = growZeroSlice(altClickTokens, n)
			clickBounds = growZeroSlice(clickBounds, n)
			if viewportEntryHasVisibleContent(*entry) {
				prevEntry = entry
			}
			continue
		}
		styledLines = append(styledLines, entry.styledLines...)
		plainLines = append(plainLines, entry.plainLines...)
		selectionIndents = append(selectionIndents, entry.selectionIndents...)
		clickTokens = append(clickTokens, entry.clickTokens...)
		altClickTokens = append(altClickTokens, entry.altClickTokens...)
		clickBounds = append(clickBounds, entry.clickBounds...)
		for range entry.styledLines {
			blockIDs = append(blockIDs, entry.blockID)
		}
		if viewportEntryHasVisibleContent(*entry) {
			prevEntry = entry
		}
	}

	streamStyled, streamPlain, streamBlockIDs := m.renderStreamViewportLines(ctx)
	styledLines = append(styledLines, streamStyled...)
	plainLines = append(plainLines, streamPlain...)
	selectionIndents = append(selectionIndents, make([]int, len(streamPlain))...)
	blockIDs = append(blockIDs, streamBlockIDs...)
	for range streamStyled {
		clickTokens = append(clickTokens, "")
		altClickTokens = append(altClickTokens, "")
		clickBounds = append(clickBounds, clickColumnRange{})
	}

	m.viewportStyledLines = styledLines
	m.viewportPlainLines = plainLines
	m.viewportSelectionIndents = selectionIndents
	m.viewportBlockIDs = blockIDs
	m.viewportClickTokens = clickTokens
	m.viewportClickAltTokens = altClickTokens
	m.viewportClickBounds = clickBounds
}

func growZeroSlice[S ~[]E, E any](s S, n int) S {
	if n <= 0 {
		return s
	}
	s = slices.Grow(s, n)
	start := len(s)
	s = s[:start+n]
	clear(s[start:])
	return s
}

func (m *Model) syncDirtyViewportRenderEntries(ctx BlockRenderContext) bool {
	if m == nil ||
		len(m.dirtyViewportBlocks) == 0 ||
		m.viewportStructureDirty ||
		!m.viewportEntryOrderMatchesDocument() ||
		len(m.viewportClickBounds) != len(m.viewportStyledLines) ||
		len(m.viewportClickAltTokens) != len(m.viewportStyledLines) ||
		len(m.viewportSelectionIndents) != len(m.viewportStyledLines) ||
		m.lastViewportRenderContextKey != viewportRenderContextKey(ctx) {
		return false
	}
	entryIndexes := make([]int, 0, len(m.dirtyViewportBlocks))
	seen := make(map[int]struct{}, len(m.dirtyViewportBlocks))
	for blockID := range m.dirtyViewportBlocks {
		idx := m.viewportRenderEntryIndex(blockID)
		if idx < 0 {
			return false
		}
		if _, ok := seen[idx]; ok {
			continue
		}
		seen[idx] = struct{}{}
		entryIndexes = append(entryIndexes, idx)
	}
	slices.SortFunc(entryIndexes, func(a, b int) int {
		return m.viewportRenderEntries[b].lineStart - m.viewportRenderEntries[a].lineStart
	})
	var compactBlocks map[string]bool
	compactComputed := false
	for _, idx := range entryIndexes {
		old := m.viewportRenderEntries[idx]
		if !old.materialized {
			return false
		}
		block := m.doc.Find(old.blockID)
		if block == nil {
			return false
		}
		wantCompact := false
		if old.compact || blockUsesHistoricalFolding(block) {
			if !compactComputed {
				compactBlocks = historicalTurnBlocks(m.doc.Blocks())
				compactComputed = true
			}
			wantCompact = compactBlocks[old.blockID]
		}
		if old.compact != wantCompact {
			return false
		}
		next := m.renderViewportEntry(block, ctx, old.viewportRowCache, old.compact)
		if next.rhythm != old.rhythm || viewportEntryHasVisibleContent(next) != viewportEntryHasVisibleContent(old) {
			return false
		}
		start := old.lineStart
		count := old.lineCount
		if start < 0 || count < 0 || start+count > len(m.viewportStyledLines) {
			return false
		}
		m.viewportStyledLines = slices.Replace(m.viewportStyledLines, start, start+count, next.styledLines...)
		m.viewportPlainLines = slices.Replace(m.viewportPlainLines, start, start+count, next.plainLines...)
		m.viewportSelectionIndents = slices.Replace(m.viewportSelectionIndents, start, start+count, next.selectionIndents...)
		m.viewportClickTokens = slices.Replace(m.viewportClickTokens, start, start+count, next.clickTokens...)
		m.viewportClickAltTokens = slices.Replace(m.viewportClickAltTokens, start, start+count, next.altClickTokens...)
		m.viewportClickBounds = slices.Replace(m.viewportClickBounds, start, start+count, next.clickBounds...)
		if count != len(next.styledLines) {
			blockIDs := make([]string, len(next.styledLines))
			for i := range blockIDs {
				blockIDs[i] = next.blockID
			}
			m.viewportBlockIDs = slices.Replace(m.viewportBlockIDs, start, start+count, blockIDs...)
		}
		next.lineStart = start
		next.lineCount = len(next.styledLines)
		m.viewportRenderEntries[idx] = next
		if delta := next.lineCount - count; delta != 0 {
			m.shiftViewportEntryLineStartsAfter(idx, delta)
		}
	}
	if m.streamLine != m.lastViewportStreamLine {
		m.rebuildViewportLineCaches(ctx)
	}
	return true
}

func blockUsesHistoricalFolding(block Block) bool {
	switch b := block.(type) {
	case *MainACPTurnBlock:
		return b != nil && b.Historical
	case *ParticipantTurnBlock:
		return b != nil && b.Historical
	default:
		return false
	}
}

func viewportEntryRenderKey(block Block, ctx BlockRenderContext, compact bool) string {
	key := viewportBlockRenderKey(block, ctx)
	if compact {
		key += "|history"
	}
	return key
}

func viewportRenderContextKey(ctx BlockRenderContext) string {
	return strconv.Itoa(ctx.Width) + "|" + strconv.Itoa(ctx.TermWidth) + "|" + ctx.renderThemeKey() + "|" + strings.TrimSpace(ctx.Workspace)
}

func (m *Model) viewportRenderEntryIndex(blockID string) int {
	blockID = strings.TrimSpace(blockID)
	if m == nil || m.doc == nil || blockID == "" {
		return -1
	}
	if i, ok := m.doc.index[blockID]; ok && i < len(m.viewportRenderEntries) && m.viewportRenderEntries[i].blockID == blockID {
		return i
	}
	return -1
}

func (m *Model) shiftViewportEntryLineStartsAfter(changedIndex int, delta int) {
	if m == nil {
		return
	}
	for i := changedIndex + 1; i < len(m.viewportRenderEntries); i++ {
		m.viewportRenderEntries[i].lineStart += delta
	}
}

func viewportRhythmForBlock(block Block) viewportRhythmClass {
	switch b := block.(type) {
	case *UserNarrativeBlock:
		return viewportRhythmUser
	case *MainACPTurnBlock, *ParticipantTurnBlock:
		return viewportRhythmPanel
	case *TranscriptBlock:
		if strings.TrimSpace(b.Raw) == "" {
			return viewportRhythmNone
		}
		switch b.Style {
		case tuikit.LineStyleUser:
			return viewportRhythmUser
		case tuikit.LineStyleTool, tuikit.LineStyleWarn, tuikit.LineStyleError, tuikit.LineStyleNote:
			return viewportRhythmOperation
		default:
			return viewportRhythmOperation
		}
	default:
		return viewportRhythmNone
	}
}

func shouldInsertViewportRhythmGap(prev, current *viewportRenderEntry) bool {
	if prev == nil || current == nil {
		return false
	}
	if !viewportEntryHasVisibleContent(*current) {
		return false
	}
	prevClass := prev.rhythm
	currentClass := current.rhythm
	if prevClass == viewportRhythmNone || currentClass == viewportRhythmNone {
		return false
	}
	if prevClass == viewportRhythmOperation && currentClass == viewportRhythmOperation {
		return false
	}
	return prevClass != currentClass
}

func viewportEntryHasVisibleContent(entry viewportRenderEntry) bool {
	if !entry.materialized {
		return entry.visible
	}
	for _, line := range entry.plainLines {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	return false
}

func (m *Model) renderStreamViewportLines(ctx BlockRenderContext) ([]string, []string, []string) {
	if strings.TrimSpace(m.streamLine) == "" {
		return nil, nil, nil
	}

	wrapWidth := maxInt(1, ctx.Width)
	if rows, ok := m.renderStreamViewportNarrativeRows(ctx, wrapWidth); ok {
		return renderedRowsToViewportLineSlices(rows)
	}

	var styledLines []string
	var plainLines []string
	var blockIDs []string

	streamLines := strings.Split(m.streamLine, "\n")
	prevStyle := m.lastCommittedStyle
	for _, sl := range streamLines {
		style := tuikit.DetectLineStyleWithContext(sl, prevStyle)

		colored := tuikit.ColorizeLogLine(sl, style, m.theme)
		wrappedStyled := hardWrapDisplayLine(colored, wrapWidth)
		plainParts := normalizeWrappedPlainSegments(graphemeHardWrap(sl, wrapWidth))

		if wrappedStyled == "" {
			styledLines = append(styledLines, "")
			plainLines = append(plainLines, "")
			blockIDs = append(blockIDs, "")
		} else {
			sParts := strings.Split(wrappedStyled, "\n")
			if len(plainParts) != len(sParts) {
				plainParts = deriveViewportPlainLines(plainParts[:0], sParts)
			}
			styledLines = append(styledLines, sParts...)
			plainLines = append(plainLines, plainParts...)
			for range sParts {
				blockIDs = append(blockIDs, "")
			}
		}

		prevStyle = style
	}

	return styledLines, plainLines, blockIDs
}

func (m *Model) renderStreamViewportNarrativeRows(ctx BlockRenderContext, width int) ([]RenderedRow, bool) {
	if m == nil || strings.TrimSpace(m.streamLine) == "" {
		return nil, false
	}
	firstLine := m.streamLine
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = firstLine[:idx]
	}
	style := tuikit.DetectLineStyleWithContext(firstLine, m.lastCommittedStyle)
	switch style {
	case tuikit.LineStyleAssistant:
		rows := RenderTextWithContext(ctx, TextRenderRequest{
			Kind:           TextAssistant,
			Mode:           RenderStream,
			MarkdownPolicy: MarkdownStableTail,
			Raw:            m.streamLine,
			Width:          width,
			LineStyle:      tuikit.LineStyleAssistant,
		}).Rows
		return rows, true
	case tuikit.LineStyleReasoning:
		rows := RenderTextWithContext(ctx, TextRenderRequest{
			Kind:           TextReasoning,
			Mode:           RenderPlain,
			MarkdownPolicy: MarkdownNone,
			Raw:            m.streamLine,
			Width:          width,
			LineStyle:      tuikit.LineStyleReasoning,
		}).Rows
		return rows, true
	default:
		return nil, false
	}
}

func renderedRowsToViewportLineSlices(rows []RenderedRow) ([]string, []string, []string) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	styledLines := make([]string, 0, len(rows))
	plainLines := make([]string, 0, len(rows))
	blockIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		styledLines = append(styledLines, row.Styled)
		plainLines = append(plainLines, row.Plain)
		blockIDs = append(blockIDs, "")
	}
	return styledLines, plainLines, blockIDs
}

// Render keys are compared only within this process. Hash strings in place
// so probing a stable block doesn't allocate for each field of every tool.
var blockHashSeed = maphash.MakeSeed()

type blockKeyBuilder struct {
	hash maphash.Hash
}

func newBlockKeyBuilder(kind BlockKind, ctx BlockRenderContext) *blockKeyBuilder {
	b := &blockKeyBuilder{}
	b.hash.SetSeed(blockHashSeed)
	b.addString(string(kind))
	b.addInt(ctx.Width)
	b.addInt(ctx.TermWidth)
	b.addString(ctx.renderThemeKey())
	b.addString(strings.TrimSpace(ctx.Workspace))
	return b
}

func (b *blockKeyBuilder) addString(v string) {
	_, _ = b.hash.WriteString(v)
	_ = b.hash.WriteByte(0)
}

func (b *blockKeyBuilder) addBool(v bool) {
	if v {
		b.addString("1")
		return
	}
	b.addString("0")
}

func (b *blockKeyBuilder) addInt(v int) {
	b.addString(strconv.Itoa(v))
}

func (b *blockKeyBuilder) addTime(v time.Time) {
	if v.IsZero() {
		b.addString("0")
		return
	}
	b.addString(strconv.FormatInt(v.UnixNano(), 10))
}

func (b *blockKeyBuilder) String() string {
	return fmt.Sprintf("%x", b.hash.Sum64())
}

func viewportBlockRenderKey(block Block, ctx BlockRenderContext) string {
	key, _ := viewportBlockRenderKeys(block, ctx)
	return key
}

// An optional second digest identifies the rendered prefix of an active main
// turn. Capture it in the same pass as the full key so a late tool mutation,
// fold or theme change invalidates both without a second history traversal.
func viewportBlockRenderKeys(block Block, ctx BlockRenderContext) (string, string) {
	var prefix string
	builder := newBlockKeyBuilder(block.Kind(), ctx)

	switch b := block.(type) {
	case *TranscriptBlock:
		builder.addString(b.Raw)
		builder.addInt(int(b.Style))
		builder.addBool(b.PreStyled)
	case *UserNarrativeBlock:
		builder.addString(b.Raw)
		builder.addBool(b.expanded)
	case *ParticipantTurnBlock:
		builder.addString(b.SessionID)
		builder.addBool(b.ChildPane)
		builder.addString(b.Actor)
		builder.addString(b.Status)
		builder.addTime(b.StartedAt)
		builder.addTime(b.EndedAt)
		writeExpandedTools(builder, b.ExpandedTools)
		writeExpandedTools(builder, b.ExpandedToolOutput)
		writeExpandedTools(builder, b.ExpandedThought)
		writeExpandedTools(builder, b.ExpandedExplore)
		writeExpandedTools(builder, b.ExpandedAgentMessages)
		writeToolPanelScrollStates(builder, b.ToolPanelScroll)
		writeSubagentEvents(builder, b.Events, ctx, b.ExpandedToolOutput)
	case *DividerBlock:
		builder.addString(b.Label)
		builder.addString(b.Text)
	case *MainACPTurnBlock:
		builder.addString(b.TurnKey)
		builder.addBool(b.followedByUser)
		builder.addString(b.Status)
		builder.addTime(b.StartedAt)
		builder.addTime(b.EndedAt)
		writeExpandedTools(builder, b.ExpandedTools)
		writeExpandedTools(builder, b.ExpandedToolOutput)
		writeExpandedTools(builder, b.ExpandedThought)
		writeExpandedTools(builder, b.ExpandedExplore)
		writeExpandedTools(builder, b.ExpandedAgentMessages)
		writeToolPanelScrollStates(builder, b.ToolPanelScroll)
		prefix = writeSubagentEvents(builder, b.Events, ctx, b.ExpandedToolOutput)
		if b.Status != "running" || b.Historical || b.followedByUser || len(b.ToolPanelScroll) != 0 {
			prefix = ""
		}
	case *WelcomeBlock:
		builder.addString(b.Version)
		builder.addString(b.announcement.text)
		builder.addString(b.announcement.emphasis)
	}

	return builder.String(), prefix
}

func writeExpandedTools(builder *blockKeyBuilder, values map[string]bool) {
	if len(values) == 0 {
		builder.addInt(0)
		return
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	builder.addInt(len(keys))
	for _, key := range keys {
		builder.addString(key)
		builder.addBool(values[key])
	}
}

func writeToolPanelScrollStates(builder *blockKeyBuilder, values map[string]toolPanelScrollState) {
	if len(values) == 0 {
		builder.addInt(0)
		return
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	builder.addInt(len(keys))
	for _, key := range keys {
		value := values[key]
		builder.addString(key)
		builder.addInt(value.Offset)
		builder.addBool(value.FollowTail)
		builder.addTime(value.ScrollbarVisibleUntil)
	}
}

func writeSubagentEvents(builder *blockKeyBuilder, events []SubagentEvent, ctx BlockRenderContext, fullOutput map[string]bool) string {
	var prefix string
	running := acpTranscriptEventsHaveRunningTool(events)
	if ctx.AnimationsEnabled && running {
		builder.addBool(subagentOutputPulseDim(ctx.SpinnerView))
	}
	builder.addInt(len(events))
	for i := range events {
		event := &events[i]
		if !running && i > 0 && i == len(events)-1 && event.Kind == SEAssistant && !event.narrativeFinal && renderableTextHasContent(event.Text) {
			prefix = builder.String()
		}
		builder.addInt(int(event.Kind))
		builder.addString(event.Text)
		builder.addString(string(event.NoticeKind))
		builder.addBool(event.narrativeFinal)
		builder.addString(event.SourceName)
		builder.addString(event.SourceRole)
		builder.addString(event.SourceID)
		builder.addString(event.SourceEventID)
		builder.addString(event.SourceProjectionID)
		builder.addString(event.MessageID)
		builder.addString(event.SourceCallID)
		if event.ActiveBuffer != nil && !event.ActiveBuffer.Empty() {
			builder.addString(event.ActiveBuffer.CacheKey())
		} else {
			builder.addString("")
		}
		builder.addTime(event.StartedAt)
		builder.addTime(event.EndedAt)
		builder.addString(event.CallID)
		builder.addString(event.Name)
		builder.addString(event.ToolKind)
		builder.addString(event.Title)
		builder.addString(event.ExplorationVerb)
		builder.addString(event.Args)
		builder.addString(event.StartArgs)
		builder.addString(event.FullArgs)
		builder.addString(event.DiffSummary)
		// Hash ordinary output in place. Re-wrapping each settled command just
		// to compute a key costs more than rendering the new assistant line.
		if len(event.Output) > maxGenericToolPanelCacheBytes && event.Kind == SEToolCall && isTerminalPanelToolEvent(*event) && !toolPanelFullOutput(fullOutput, event.CallID) {
			builder.addString(toolOutputRenderKey(event.Name, true, event.Output, ctx.Width))
		} else {
			builder.addString(event.Output)
		}
		builder.addString(event.OutputMessageID)
		builder.addString(event.OutputMessage)
		builder.addString(event.Activity)
		builder.addBool(event.OutputNarrative)
		builder.addBool(event.OutputNarrativeBoundary)
		builder.addBool(event.Terminal)
		builder.addBool(event.OutputSynthetic)
		builder.addString(event.ParentToolCallID)
		builder.addString(event.ParentToolName)
		builder.addBool(event.desktopWorld != nil)
		if desktop := event.desktopWorld; desktop != nil {
			builder.addString(desktop.app)
			builder.addBool(desktop.search)
			builder.addString(desktop.query)
			builder.addBool(desktop.scopedEmpty)
			builder.addInt(len(desktop.actions))
			for _, action := range desktop.actions {
				builder.addString(action.phrase)
				builder.addString(action.short)
				builder.addBool(action.read)
			}
		}
		builder.addString(event.ScriptCompletion)
		builder.addBool(event.OutputCollection)
		builder.addBool(event.OutputTerminal)
		builder.addString(event.MessageTarget)
		builder.addString(event.TaskHandle)
		builder.addString(event.TaskAction)
		builder.addString(event.TaskInput)
		builder.addString(event.TaskTargetKind)
		builder.addBool(event.Done)
		builder.addBool(event.Err)
		builder.addString(event.ApprovalTool)
		builder.addString(event.ApprovalCommand)
		builder.addString(event.ApprovalStatus)
		builder.addString(event.ApprovalText)
		builder.addInt(len(event.PlanEntries))
		for _, entry := range event.PlanEntries {
			builder.addString(entry.Content)
			builder.addString(entry.Status)
		}
	}
	return prefix
}
