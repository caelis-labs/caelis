package tuiapp

import (
	"slices"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

// viewportRowCache owns incremental wrapping for both the main transcript and
// detached overlays. Whole source rows, including interaction metadata, define
// reuse; offsets preserve boundaries when one source row spans several lines.
type viewportRowCache struct {
	wrappedViewportRows
	blockID        string
	contextKey     string
	height         int
	sourceRows     []RenderedRow
	assistantStart int
	prefixKey      string
	// fixedLines is populated only by overlays that need width-normalized rows.
	fixedLines []string
}

func (m *Model) renderViewportRowCache(block Block, ctx BlockRenderContext, previous viewportRowCache) viewportRowCache {
	m.observeBlockRender(block.Kind())
	cache := m.renderViewportRowCacheFromRows(block, ctx, previous, block.Render(ctx))
	cache.prefixKey = ""
	return cache
}

func (m *Model) renderAssistantViewportRows(b *MainACPTurnBlock, ctx BlockRenderContext, previous viewportRowCache, key string) viewportRowCache {
	start := previous.assistantStart
	if key == previous.prefixKey && previous.blockID == b.id && previous.height == ctx.Height && start > 0 && start < len(previous.sourceRows) {
		width := maxInt(8, ctx.Width)
		tail := renderParticipantTurnNarrativeEventRows(b.id, b.Events[len(b.Events)-1], tuikit.LineStyleAssistant, width, ctx, true)
		if len(tail) > 0 {
			markACPTranscriptSelectionIndents(tail)
			tail = protectActiveNarrativeRepaintRows(tail, width)
			tail = b.compactHeightBudget.apply(b.id, start, tail, b.Events, b.Status, ctx)
			cache := m.rewrapViewportTail(b, ctx, previous, tail, start)
			cache.assistantStart, cache.prefixKey = start, key
			return cache
		}
	}
	start = 0
	rows := b.renderRows(ctx, &start)
	cache := m.renderViewportRowCacheFromRows(b, ctx, previous, rows)
	cache.assistantStart, cache.prefixKey = start, key
	return cache
}

func (m *Model) renderViewportRowCacheFromRows(block Block, ctx BlockRenderContext, previous viewportRowCache, source []RenderedRow) viewportRowCache {
	if previous.blockID != block.BlockID() || previous.contextKey != viewportRenderContextKey(ctx) || previous.height != ctx.Height {
		previous = viewportRowCache{}
	}
	return m.rewrapViewportTail(block, ctx, previous, source, 0)
}

// rewrapViewportTail consumes the previous cache. The cache owns its slices,
// separate from both block-owned source rows and the composed viewport. Only
// the changed span is wrapped and replaced, even for a many-thousand-line turn.
func (m *Model) rewrapViewportTail(block Block, ctx BlockRenderContext, previous viewportRowCache, source []RenderedRow, prefix int) viewportRowCache {
	for len(source) > 0 && prefix < len(previous.sourceRows) && source[0] == previous.sourceRows[prefix] {
		prefix++
		source = source[1:]
	}
	if len(source) == 0 && prefix == len(previous.sourceRows) && previous.contextKey != "" {
		return previous
	}
	suffix := 0
	for suffix < len(source) && suffix < len(previous.sourceRows)-prefix && source[len(source)-1-suffix] == previous.sourceRows[len(previous.sourceRows)-1-suffix] {
		suffix++
	}
	source = source[:len(source)-suffix]
	start, end := 0, len(previous.styledLines)
	if prefix > 0 {
		start = previous.sourceOffsets[prefix]
	}
	if suffix > 0 {
		end = previous.sourceOffsets[len(previous.sourceRows)-suffix]
	}
	wrapped := m.wrapRenderedRowsForViewport(block, source, ctx.Width, ctx)
	changedLines := len(wrapped.styledLines)
	if len(previous.sourceOffsets) > 0 {
		for i := range wrapped.sourceOffsets {
			wrapped.sourceOffsets[i] += start
		}
		offsets := slices.Replace(previous.sourceOffsets, prefix, len(previous.sourceOffsets)-suffix, wrapped.sourceOffsets...)
		delta := start + changedLines - end
		for i := len(offsets) - suffix; delta != 0 && i < len(offsets); i++ {
			offsets[i] += delta
		}
		wrapped.sourceOffsets = offsets
		wrapped.styledLines = slices.Replace(previous.styledLines, start, end, wrapped.styledLines...)
		wrapped.plainLines = slices.Replace(previous.plainLines, start, end, wrapped.plainLines...)
		wrapped.selectionIndents = slices.Replace(previous.selectionIndents, start, end, wrapped.selectionIndents...)
		wrapped.clickTokens = slices.Replace(previous.clickTokens, start, end, wrapped.clickTokens...)
		wrapped.altClickTokens = slices.Replace(previous.altClickTokens, start, end, wrapped.altClickTokens...)
		wrapped.clickBounds = slices.Replace(previous.clickBounds, start, end, wrapped.clickBounds...)
	}
	var fixed []string
	if previous.fixedLines != nil {
		fixed = make([]string, len(wrapped.styledLines))
		copy(fixed, previous.fixedLines[:start])
		copy(fixed[start+changedLines:], previous.fixedLines[end:])
	}
	return viewportRowCache{
		wrappedViewportRows: wrapped, blockID: block.BlockID(), contextKey: viewportRenderContextKey(ctx), height: ctx.Height,
		sourceRows: slices.Replace(previous.sourceRows, prefix, len(previous.sourceRows)-suffix, source...), fixedLines: fixed,
	}
}

func (c *viewportRowCache) fixedWidthLines(width int) []string {
	if c.fixedLines == nil {
		c.fixedLines = make([]string, len(c.styledLines))
	}
	for index, line := range c.styledLines {
		if c.fixedLines[index] == "" {
			c.fixedLines[index] = normalizeFullscreenFrameLine(line, width)
		}
	}
	return c.fixedLines
}
