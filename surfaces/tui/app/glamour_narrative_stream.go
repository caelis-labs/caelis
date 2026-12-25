package tuiapp

import (
	"bytes"
	"iter"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

// The active assistant renderer deliberately keeps the unstable suffix as raw
// Markdown source. Only a stable prefix is parsed by Glamour, which avoids a
// second, incomplete Markdown implementation while retaining the existing
// bounded repaint and viewport-row contracts.
func glamourStreamingNarrativeRowsObservedForKey(streamKey, blockID, raw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme, observeGlamour func()) ([]RenderedRow, int, bool) {
	return glamourStreamingNarrativeRowsObservedForKeyWithThemeKey(streamKey, blockID, raw, rolePrefix, roleStyle, width, theme, themeRenderCacheKey(theme), observeGlamour)
}

func glamourStreamingNarrativeRowsObservedForKeyWithThemeKey(streamKey, blockID, raw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme, themeKey string, observeGlamour func()) ([]RenderedRow, int, bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, 0, false
	}
	raw = normalizeTextRenderRaw(raw)
	stableRaw, tailRaw := splitStableStreamingMarkdown(raw)
	prefixWidth := maxInt(graphemeWidth(rolePrefix), 0)
	bodyWidth := maxInt(1, width-prefixWidth)
	if strings.TrimSpace(stableRaw) == "" {
		return renderPlainStreamingNarrativeTailRows(blockID, raw, rolePrefix, roleStyle, bodyWidth, theme, true), 0, false
	}
	prefixRows, glamourCalls, cacheHit := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(streamKey, blockID, stableRaw, rolePrefix, roleStyle, width, theme, themeKey, observeGlamour)
	if len(prefixRows) == 0 {
		return renderPlainStreamingNarrativeTailRows(blockID, raw, rolePrefix, roleStyle, bodyWidth, theme, true), glamourCalls, cacheHit
	}
	tailRows := renderPlainStreamingNarrativeTailRows(blockID, tailRaw, "", roleStyle, bodyWidth, theme, true)
	return joinStreamingNarrativeRows(blockID, stableRaw, prefixRows, tailRows, bodyWidth), glamourCalls, cacheHit
}

const (
	streamingStableTailMinRunes       = 96
	streamingNarrativeRendererVersion = "stream-raw-tail-v1"
	streamingNarrativeCacheMaxEntries = 128
)

func renderPlainStreamingNarrativeTailRows(blockID, raw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme, active bool) []RenderedRow {
	raw = normalizeTextRenderRaw(raw)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	raw = strings.Trim(raw, "\n")
	if width <= 0 {
		width = 1
	}

	bodyStyle := theme.TextStyle()
	if roleStyle == tuikit.LineStyleReasoning {
		bodyStyle = theme.ReasoningStyle()
	}
	styledRolePrefix := ""
	if rolePrefix != "" {
		styledRolePrefix = tuikit.ColorizeLogLine(rolePrefix, roleStyle, theme)
	}

	rawLines := strings.Split(raw, "\n")
	rows := make([]RenderedRow, 0, len(rawLines)+4)
	firstOutputLine := true
	for _, rawLine := range rawLines {
		segments := graphemeHardWrap(rawLine, width)
		for _, segment := range segments {
			plain := segment
			styled := bodyStyle.Render(segment)
			if firstOutputLine && rolePrefix != "" {
				plain = rolePrefix + plain
				styled = styledRolePrefix + styled
			}
			firstOutputLine = false
			rows = append(rows, RenderedRow{
				Styled:     styled,
				Plain:      plain,
				BlockID:    blockID,
				PreWrapped: true,
				activeTail: active,
			})
		}
	}
	return rows
}

func joinStreamingNarrativeRows(blockID, stableRaw string, prefixRows, tailRows []RenderedRow, bodyWidth int) []RenderedRow {
	if len(prefixRows) == 0 {
		return tailRows
	}
	if len(tailRows) == 0 {
		return prefixRows
	}
	separatorRows := 0
	if hasStreamingParagraphBoundary(stableRaw) {
		separatorRows = 1
	}
	rows := make([]RenderedRow, 0, len(prefixRows)+separatorRows+len(tailRows))
	rows = append(rows, prefixRows...)
	if separatorRows > 0 {
		separator := strings.Repeat(" ", bodyWidth)
		rows = append(rows, RenderedRow{Styled: separator, Plain: "", BlockID: blockID, PreWrapped: true})
	}
	rows = append(rows, tailRows...)
	return rows
}

func cachedStreamingNarrativePrefixRowsForKey(streamKey, blockID, stableRaw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme, observeGlamour func()) ([]RenderedRow, int, bool) {
	return cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(streamKey, blockID, stableRaw, rolePrefix, roleStyle, width, theme, themeRenderCacheKey(theme), observeGlamour)
}

func cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(streamKey, blockID, stableRaw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme, themeKey string, observeGlamour func()) ([]RenderedRow, int, bool) {
	if streamKey == "" || blockID == "" || strings.TrimSpace(stableRaw) == "" {
		return nil, 0, false
	}
	if themeKey == "" {
		themeKey = themeRenderCacheKey(theme)
	}
	var prevEntry streamingNarrativeCacheEntry
	var hasExtendablePrev bool
	glamourStreamingCache.Lock()
	if entry, ok := glamourStreamingCache.entries[streamKey]; ok {
		if streamingNarrativeCacheEntryMatches(entry, blockID, stableRaw, rolePrefix, roleStyle, width, themeKey) {
			touchStreamingNarrativeCacheKeyLocked(streamKey)
			rows := cloneRenderedRows(entry.renderedRows)
			glamourStreamingCache.Unlock()
			return rows, 0, true
		}
		if streamingNarrativeCacheEntryCanExtend(entry, blockID, stableRaw, rolePrefix, roleStyle, width, themeKey) {
			prevEntry = entry
			prevEntry.renderedRows = cloneRenderedRows(entry.renderedRows)
			hasExtendablePrev = true
		}
	}
	glamourStreamingCache.Unlock()

	if hasExtendablePrev {
		deltaRaw := stableRaw[len(prevEntry.stableRaw):]
		if rows, calls, hit, ok := extendStreamingNarrativePrefixRows(streamKey, blockID, prevEntry, stableRaw, deltaRaw, rolePrefix, roleStyle, width, theme, themeKey, observeGlamour); ok {
			return rows, calls, hit
		}
	}

	if observeGlamour != nil {
		observeGlamour()
	}
	wrapWidth := narrativeWrapWidth(width, rolePrefix)
	rows, trailing := glamourNarrativeRowsWithWrapWidthAndThemeKey(blockID, stableRaw, rolePrefix, roleStyle, wrapWidth, theme, themeKey)
	if len(rows) == 0 {
		return nil, 1, false
	}
	meta := analyzeStreamingMarkdownChunk(stableRaw)
	meta.trailingBlankRows = trailing
	storeStreamingNarrativeCacheEntry(streamKey, streamingNarrativeCacheEntry{
		blockID:               blockID,
		width:                 width,
		themeKey:              themeKey,
		role:                  roleStyle,
		rendererVersion:       streamingNarrativeRendererVersion,
		stableRaw:             stableRaw,
		rolePrefix:            rolePrefix,
		renderedRows:          cloneRenderedRows(rows),
		streamingMarkdownMeta: meta,
	})
	return rows, 1, false
}

func streamingNarrativeCacheEntryMatches(entry streamingNarrativeCacheEntry, blockID, stableRaw, rolePrefix string, roleStyle tuikit.LineStyle, width int, themeKey string) bool {
	return entry.blockID == blockID &&
		entry.width == width &&
		entry.themeKey == themeKey &&
		entry.role == roleStyle &&
		entry.rendererVersion == streamingNarrativeRendererVersion &&
		entry.stableRaw == stableRaw &&
		entry.rolePrefix == rolePrefix
}

func streamingNarrativeCacheEntryCanExtend(entry streamingNarrativeCacheEntry, blockID, stableRaw, rolePrefix string, roleStyle tuikit.LineStyle, width int, themeKey string) bool {
	return entry.blockID == blockID &&
		entry.width == width &&
		entry.themeKey == themeKey &&
		entry.role == roleStyle &&
		entry.rendererVersion == streamingNarrativeRendererVersion &&
		entry.rolePrefix == rolePrefix &&
		entry.stableRaw != "" &&
		len(entry.renderedRows) > 0 &&
		len(stableRaw) > len(entry.stableRaw) &&
		strings.HasPrefix(stableRaw, entry.stableRaw)
}

func extendStreamingNarrativePrefixRows(
	streamKey, blockID string,
	prev streamingNarrativeCacheEntry,
	stableRaw, deltaRaw, rolePrefix string,
	roleStyle tuikit.LineStyle,
	width int,
	theme tuikit.Theme,
	themeKey string,
	observeGlamour func(),
) ([]RenderedRow, int, bool, bool) {
	if !hasStreamingParagraphBoundary(prev.stableRaw) {
		return nil, 0, false, false
	}
	if strings.TrimSpace(deltaRaw) == "" {
		storeStreamingNarrativeCacheEntry(streamKey, streamingNarrativeCacheEntry{
			blockID:               blockID,
			width:                 width,
			themeKey:              themeKey,
			role:                  roleStyle,
			rendererVersion:       streamingNarrativeRendererVersion,
			stableRaw:             stableRaw,
			rolePrefix:            rolePrefix,
			renderedRows:          cloneRenderedRows(prev.renderedRows),
			streamingMarkdownMeta: prev.streamingMarkdownMeta,
		})
		return prev.renderedRows, 0, true, true
	}
	if prev.hasLinkRefDef || prev.endsWithUnclosedBlock || prev.endsWithDefList || prev.unsafeEnd {
		return nil, 0, false, false
	}
	if startsWithDefinitionListMarker(deltaRaw) {
		return nil, 0, false, false
	}
	if prev.endsWithList && startsWithListOrIndentedContinuation(deltaRaw) {
		return nil, 0, false, false
	}
	if prev.endsWithIndentedCode && isMarkdownIndentedCodeLine(firstNonEmptyLine(deltaRaw)) {
		return nil, 0, false, false
	}
	deltaMeta := analyzeStreamingMarkdownChunk(deltaRaw)
	if deltaMeta.hasLinkRefDef || deltaMeta.unsafeStart {
		return nil, 0, false, false
	}
	if observeGlamour != nil {
		observeGlamour()
	}
	glamourWidth := narrativeWrapWidth(width, rolePrefix)
	deltaRows, trailing := glamourNarrativeRowsWithWrapWidthAndThemeKey(blockID, deltaRaw, "", roleStyle, glamourWidth, theme, themeKey)
	if len(deltaRows) == 0 {
		return nil, 0, false, false
	}
	// Preserve the list's actual trailing layout in addition to the normal
	// block separator. A later plain item can consume all nested block spacing.
	separators := 1
	if prev.endsWithList {
		separators += prev.trailingBlankRows
	}
	rows := make([]RenderedRow, 0, len(prev.renderedRows)+separators+len(deltaRows))
	rows = append(rows, prev.renderedRows...)
	for range separators {
		rows = append(rows, RenderedRow{BlockID: blockID, PreWrapped: true})
	}
	rows = append(rows, deltaRows...)
	deltaMeta.trailingBlankRows = trailing
	storeStreamingNarrativeCacheEntry(streamKey, streamingNarrativeCacheEntry{
		blockID:               blockID,
		width:                 width,
		themeKey:              themeKey,
		role:                  roleStyle,
		rendererVersion:       streamingNarrativeRendererVersion,
		stableRaw:             stableRaw,
		rolePrefix:            rolePrefix,
		renderedRows:          cloneRenderedRows(rows),
		streamingMarkdownMeta: deltaMeta,
	})
	return rows, 1, false, true
}

type streamingMarkdownMeta struct {
	unsafeStart           bool
	unsafeEnd             bool
	hasLinkRefDef         bool
	endsWithList          bool
	trailingBlankRows     int
	endsWithDefList       bool
	endsWithIndentedCode  bool
	endsWithUnclosedBlock bool
}

var (
	markdownLinkRefParser = goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.DefinitionList),
	).Parser()
	markdownHTMLType1OpenRegexp  = regexp.MustCompile(`(?i)^[ ]{0,3}<(script|pre|style|textarea)(?:\s.*|>.*|/>.*|)(?:\r\n|\n)?$`)
	markdownHTMLType1CloseRegexp = regexp.MustCompile(`(?i)</(?:script|pre|style|textarea)>`)
)

func markdownIndentColumns(line string) (cols int, idx int) {
	for idx < len(line) {
		switch line[idx] {
		case ' ':
			cols++
			idx++
		case '\t':
			cols += 4 - (cols % 4)
			idx++
		default:
			return cols, idx
		}
	}
	return cols, idx
}

func markdownFenceUpdate(line string, fenceChar byte, fenceLen int) (byte, int, bool) {
	cols, idx := markdownIndentColumns(line)
	if cols >= 4 || idx >= len(line) {
		return fenceChar, fenceLen, false
	}
	rest := line[idx:]
	if len(rest) < 3 || (rest[0] != '`' && rest[0] != '~') {
		return fenceChar, fenceLen, false
	}
	ch := rest[0]
	count := 1
	for count < len(rest) && rest[count] == ch {
		count++
	}
	if count < 3 {
		return fenceChar, fenceLen, false
	}
	tail := strings.TrimRight(rest[count:], " \t\r\n")
	if fenceChar == 0 {
		// CommonMark / Goldmark: backtick fence info strings cannot contain backticks.
		if ch == '`' && strings.IndexByte(tail, '`') >= 0 {
			return 0, 0, false
		}
		return ch, count, true
	}
	if ch == fenceChar && count >= fenceLen && strings.TrimSpace(tail) == "" {
		return 0, 0, true
	}
	return fenceChar, fenceLen, false
}

// markdownHTMLBlockUpdate tracks CommonMark / Goldmark HTML block types 1-5,
// which can span blank lines until their closing sequence appears.
func markdownHTMLBlockUpdate(line string, htmlBlockType int) int {
	if htmlBlockType != 0 {
		if markdownHTMLBlockCloses(line, htmlBlockType) {
			return 0
		}
		return htmlBlockType
	}
	spaces := 0
	for spaces < len(line) && spaces < 4 && line[spaces] == ' ' {
		spaces++
	}
	if spaces >= 4 || spaces >= len(line) || line[spaces] != '<' {
		return 0
	}
	rest := line[spaces:]
	opened := 0
	switch {
	case strings.HasPrefix(rest, "<!--"):
		opened = 2
	case strings.HasPrefix(rest, "<?"):
		opened = 3
	case strings.HasPrefix(rest, "<![CDATA["):
		opened = 5
	case len(rest) >= 3 && rest[1] == '!' && rest[2] >= 'A' && rest[2] <= 'Z':
		opened = 4
	case markdownHTMLType1OpenRegexp.MatchString(line):
		opened = 1
	}
	if opened == 0 {
		return 0
	}
	if markdownHTMLBlockCloses(line, opened) {
		return 0
	}
	return opened
}

func markdownHTMLBlockCloses(line string, htmlBlockType int) bool {
	switch htmlBlockType {
	case 1:
		return markdownHTMLType1CloseRegexp.MatchString(line)
	case 2:
		return strings.Contains(line, "-->")
	case 3:
		return strings.Contains(line, "?>")
	case 4:
		return strings.IndexByte(line, '>') >= 0
	case 5:
		return strings.Contains(line, "]]>")
	default:
		return false
	}
}

func streamingMarkdownEndsInsideOpenBlock(raw string) bool {
	fenceChar := byte(0)
	fenceLen := 0
	htmlBlockType := 0
	for segment := range strings.Lines(raw) {
		if htmlBlockType != 0 {
			htmlBlockType = markdownHTMLBlockUpdate(segment, htmlBlockType)
		} else if fenceChar != 0 {
			fenceChar, fenceLen, _ = markdownFenceUpdate(segment, fenceChar, fenceLen)
		} else if strings.TrimSpace(segment) != "" {
			var toggled bool
			fenceChar, fenceLen, toggled = markdownFenceUpdate(segment, 0, 0)
			if !toggled {
				htmlBlockType = markdownHTMLBlockUpdate(segment, 0)
			}
		}
	}
	return fenceChar != 0 || htmlBlockType != 0
}

func analyzeStreamingMarkdownChunk(raw string) streamingMarkdownMeta {
	pc := parser.NewContext()
	source := []byte(raw)
	doc := markdownLinkRefParser.Parse(text.NewReader(source), parser.WithContext(pc))
	meta := streamingMarkdownMeta{
		unsafeStart:           ambiguousMarkdownSpacing(doc.FirstChild(), source),
		unsafeEnd:             ambiguousMarkdownSpacing(doc.LastChild(), source),
		hasLinkRefDef:         len(pc.References()) > 0,
		endsWithUnclosedBlock: streamingMarkdownEndsInsideOpenBlock(raw),
	}
	last := doc.LastChild()
	if last == nil {
		return meta
	}
	switch last.(type) {
	case *ast.List:
		meta.endsWithList = true
	case *extast.DefinitionList:
		meta.endsWithDefList = true
	case *ast.CodeBlock:
		meta.endsWithIndentedCode = true
	}
	return meta
}

// Glamour can join HTML directly to adjacent text or render a blank block
// entirely as padding. Trimming a standalone chunk loses that spacing.
func ambiguousMarkdownSpacing(node ast.Node, source []byte) bool {
	switch node.(type) {
	case nil, *ast.HTMLBlock:
		return true
	case *ast.Heading, *ast.FencedCodeBlock, *ast.CodeBlock:
		lines := node.Lines()
		for i := range lines.Len() {
			segment := lines.At(i)
			if len(bytes.TrimSpace(segment.Value(source))) > 0 {
				return false
			}
		}
		return true
	}
	return false
}

func containsMarkdownLinkRefDefinition(raw string) bool {
	if !strings.Contains(raw, "]:") {
		return false
	}
	pc := parser.NewContext()
	markdownLinkRefParser.Parse(text.NewReader([]byte(raw)), parser.WithContext(pc))
	return len(pc.References()) > 0
}

func firstNonEmptyLine(raw string) string {
	for segment := range strings.Lines(raw) {
		if strings.TrimSpace(segment) != "" {
			return segment
		}
	}
	return ""
}

func startsWithDefinitionListMarker(raw string) bool {
	line := firstNonEmptyLine(raw)
	if line == "" {
		return false
	}
	trimmed := strings.TrimLeft(line, " ")
	return len(line)-len(trimmed) <= 3 && strings.HasPrefix(trimmed, ":")
}

func isMarkdownIndentedCodeLine(line string) bool {
	cols, _ := markdownIndentColumns(line)
	return cols >= 4
}

func isMarkdownListMarkerLine(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '-', '*', '+':
		if len(trimmed) == 1 {
			return true
		}
		return trimmed[1] == ' ' || trimmed[1] == '\t' || trimmed[1] == '\r' || trimmed[1] == '\n'
	}
	if trimmed[0] >= '0' && trimmed[0] <= '9' {
		i := 0
		for i < len(trimmed) && i < 9 && trimmed[i] >= '0' && trimmed[i] <= '9' {
			i++
		}
		if i > 0 && i < len(trimmed) && (trimmed[i] == '.' || trimmed[i] == ')') {
			if i+1 == len(trimmed) {
				return true
			}
			next := trimmed[i+1]
			return next == ' ' || next == '\t' || next == '\r' || next == '\n'
		}
	}
	return false
}

func startsWithListOrIndentedContinuation(raw string) bool {
	line := firstNonEmptyLine(raw)
	if line == "" {
		return false
	}
	cols, _ := markdownIndentColumns(line)
	return cols >= 2 || isMarkdownListMarkerLine(line)
}

func storeStreamingNarrativeCacheEntry(streamKey string, entry streamingNarrativeCacheEntry) {
	if streamKey == "" {
		return
	}
	glamourStreamingCache.Lock()
	defer glamourStreamingCache.Unlock()
	if glamourStreamingCache.entries == nil {
		glamourStreamingCache.entries = make(map[string]streamingNarrativeCacheEntry, streamingNarrativeCacheMaxEntries)
	}
	if _, ok := glamourStreamingCache.entries[streamKey]; !ok && len(glamourStreamingCache.order) >= streamingNarrativeCacheMaxEntries {
		evict := glamourStreamingCache.order[0]
		glamourStreamingCache.order = glamourStreamingCache.order[1:]
		delete(glamourStreamingCache.entries, evict)
	}
	glamourStreamingCache.entries[streamKey] = entry
	touchStreamingNarrativeCacheKeyLocked(streamKey)
}

func touchStreamingNarrativeCacheKeyLocked(streamKey string) {
	for i, key := range glamourStreamingCache.order {
		if key != streamKey {
			continue
		}
		copy(glamourStreamingCache.order[i:], glamourStreamingCache.order[i+1:])
		glamourStreamingCache.order = glamourStreamingCache.order[:len(glamourStreamingCache.order)-1]
		break
	}
	glamourStreamingCache.order = append(glamourStreamingCache.order, streamKey)
}

func compatibleStreamingNarrativeFallbackRowsForKey(streamKey, blockID, raw, rolePrefix string, roleStyle tuikit.LineStyle, width int, theme tuikit.Theme) []RenderedRow {
	if streamKey == "" || blockID == "" || strings.TrimSpace(raw) == "" {
		return nil
	}
	themeKey := themeRenderCacheKey(theme)
	glamourStreamingCache.Lock()
	entry, ok := glamourStreamingCache.entries[streamKey]
	if !ok || entry.width != width || entry.themeKey != themeKey || entry.role != roleStyle || entry.rendererVersion != streamingNarrativeRendererVersion || entry.rolePrefix != rolePrefix || entry.stableRaw == "" || !strings.HasPrefix(raw, entry.stableRaw) {
		glamourStreamingCache.Unlock()
		return nil
	}
	prefixRows := cloneRenderedRows(entry.renderedRows)
	glamourStreamingCache.Unlock()

	remaining := strings.TrimPrefix(raw, entry.stableRaw)
	prefixWidth := maxInt(graphemeWidth(rolePrefix), 0)
	bodyWidth := maxInt(1, width-prefixWidth)
	tailRows := renderPlainStreamingNarrativeTailRows(blockID, remaining, "", roleStyle, bodyWidth, theme, false)
	return joinStreamingNarrativeRows(blockID, entry.stableRaw, prefixRows, tailRows, bodyWidth)
}

func releaseStreamingNarrativeCacheEntry(streamKey string) {
	if streamKey == "" {
		return
	}
	glamourStreamingCache.Lock()
	delete(glamourStreamingCache.entries, streamKey)
	for i, key := range glamourStreamingCache.order {
		if key != streamKey {
			continue
		}
		copy(glamourStreamingCache.order[i:], glamourStreamingCache.order[i+1:])
		glamourStreamingCache.order = glamourStreamingCache.order[:len(glamourStreamingCache.order)-1]
		break
	}
	glamourStreamingCache.Unlock()
}

func cloneRenderedRows(rows []RenderedRow) []RenderedRow {
	if len(rows) == 0 {
		return nil
	}
	out := make([]RenderedRow, len(rows))
	copy(out, rows)
	return out
}

func hasStreamingParagraphBoundary(raw string) bool {
	last, ok := strings.CutSuffix(raw, "\n")
	if !ok {
		return false
	}
	return strings.HasSuffix(strings.TrimRight(last, " \t\r"), "\n")
}

// splitStableStreamingMarkdown is only a promotion boundary detector. It does
// not parse or render Markdown; the suffix stays byte-for-byte source text
// (apart from normalized line endings) until it is promoted or sealed.
func splitStableStreamingMarkdown(raw string) (stableRaw string, tailRaw string) {
	return splitStableStreamingMarkdownContinuation(raw, false)
}

// splitStableStreamingMarkdownContinuation applies the same promotion rules
// after an already-rendered stable boundary. The initial stream keeps a
// two-tail window before invoking Glamour at all. Once a prefix exists, the
// retained tail already starts at a safe block boundary, so waiting for that
// whole initial window again would make fine-grained streams lag behind an
// equivalent one-shot projection.
func splitStableStreamingMarkdownContinuation(raw string, hasStablePrefix bool) (stableRaw string, tailRaw string) {
	raw = normalizeTextRenderRaw(raw)
	minimumRunes := streamingStableTailMinRunes * 2
	if hasStablePrefix {
		minimumRunes = streamingStableTailMinRunes + 1
	}
	if utf8.RuneCountInString(raw) < minimumRunes {
		return "", raw
	}
	lastBoundary := 0
	for boundary := range streamingMarkdownBoundariesBefore(raw, streamingStableTailCutoff(raw)) {
		lastBoundary = boundary
	}
	if strings.TrimSpace(raw[:lastBoundary]) == "" {
		return "", raw
	}
	return raw[:lastBoundary], raw[lastBoundary:]
}

type streamingBoundaryContainer uint8

const (
	streamingBoundaryPlain streamingBoundaryContainer = iota
	streamingBoundaryList
	streamingBoundaryDefList
	streamingBoundaryIndentedCode
)

// streamingMarkdownBoundaries yields complete blank-line ends outside fenced
// code blocks and multi-line HTML blocks (Types 1-5) where the next non-blank
// line does not continue an open list, definition list, or indented code block.
func streamingMarkdownBoundaries(raw string) iter.Seq[int] {
	return streamingMarkdownBoundariesBefore(raw, len(raw))
}

func streamingMarkdownBoundariesBefore(raw string, limit int) iter.Seq[int] {
	if limit > len(raw) {
		limit = len(raw)
	}
	return func(yield func(int) bool) {
		offset := 0
		fenceChar := byte(0)
		fenceLen := 0
		htmlBlockType := 0
		container := streamingBoundaryPlain
		atBlockStart := true
		cachedLookaheadEnd := -1
		cachedLookaheadCols := 0
		cachedLookaheadDefMarker := false
		cachedLookaheadHasNext := false
		for segment := range strings.Lines(raw[:limit]) {
			if !strings.HasSuffix(segment, "\n") {
				return
			}
			trimmed := strings.TrimSpace(segment)
			if htmlBlockType != 0 {
				htmlBlockType = markdownHTMLBlockUpdate(segment, htmlBlockType)
			} else if fenceChar != 0 {
				fenceChar, fenceLen, _ = markdownFenceUpdate(segment, fenceChar, fenceLen)
			} else if trimmed == "" {
				atBlockStart = true
			} else {
				cols, _ := markdownIndentColumns(segment)
				var toggled bool
				fenceChar, fenceLen, toggled = markdownFenceUpdate(segment, 0, 0)
				if !toggled {
					htmlBlockType = markdownHTMLBlockUpdate(segment, 0)
				}
				if toggled || htmlBlockType != 0 {
					if cols < 2 {
						container = streamingBoundaryPlain
					}
				} else {
					container = updateStreamingBoundaryContainer(container, atBlockStart, cols, segment)
				}
				atBlockStart = false
			}
			offset += len(segment)
			if fenceChar == 0 && htmlBlockType == 0 && trimmed == "" {
				nextCols, nextDefMarker, hasNext := streamingMarkdownNextBlockProperties(
					raw,
					offset,
					&cachedLookaheadEnd,
					&cachedLookaheadCols,
					&cachedLookaheadDefMarker,
					&cachedLookaheadHasNext,
				)
				if !streamingMarkdownBoundarySafe(container, nextCols, nextDefMarker, hasNext) {
					continue
				}
				if !yield(offset) {
					return
				}
			}
		}
	}
}

func updateStreamingBoundaryContainer(prev streamingBoundaryContainer, atBlockStart bool, cols int, line string) streamingBoundaryContainer {
	if isMarkdownListMarkerLine(line) {
		return streamingBoundaryList
	}
	if startsWithDefinitionListMarker(line) {
		return streamingBoundaryDefList
	}
	if !atBlockStart {
		return prev
	}
	if (prev == streamingBoundaryList || prev == streamingBoundaryDefList) && cols >= 2 {
		return prev
	}
	if cols >= 4 {
		return streamingBoundaryIndentedCode
	}
	return streamingBoundaryPlain
}

func streamingMarkdownBoundarySafe(container streamingBoundaryContainer, nextCols int, nextDefMarker bool, hasNext bool) bool {
	if !hasNext {
		return true
	}
	if nextDefMarker {
		return false
	}
	switch container {
	case streamingBoundaryList, streamingBoundaryDefList:
		return nextCols < 2
	case streamingBoundaryIndentedCode:
		return nextCols < 4
	default:
		return true
	}
}

func streamingMarkdownNextBlockProperties(raw string, offset int, cachedEnd *int, cachedCols *int, cachedDefMarker *bool, cachedHasNext *bool) (int, bool, bool) {
	if offset < *cachedEnd {
		return *cachedCols, *cachedDefMarker, *cachedHasNext
	}
	pos := offset
	for pos < len(raw) {
		end := len(raw)
		if nl := strings.IndexByte(raw[pos:], '\n'); nl >= 0 {
			end = pos + nl + 1
		}
		line := raw[pos:end]
		if strings.TrimSpace(line) != "" {
			cols, _ := markdownIndentColumns(line)
			*cachedEnd = end
			*cachedCols = cols
			*cachedDefMarker = startsWithDefinitionListMarker(line)
			*cachedHasNext = true
			return *cachedCols, *cachedDefMarker, true
		}
		pos = end
	}
	*cachedEnd = len(raw)
	*cachedCols = 0
	*cachedDefMarker = false
	*cachedHasNext = false
	return 0, false, false
}

// A cut can leave enough non-leading tail runes only at or before this point.
// Finding it once avoids recounting the suffix at every blank line.
func streamingStableTailCutoff(raw string) int {
	end := len(strings.TrimRightFunc(raw, unicode.IsSpace))
	for count := 1; end > 0; count++ {
		r, size := utf8.DecodeLastRuneInString(raw[:end])
		end -= size
		if count >= streamingStableTailMinRunes && !unicode.IsSpace(r) {
			return end
		}
	}
	return 0
}
