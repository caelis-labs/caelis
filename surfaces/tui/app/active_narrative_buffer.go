package tuiapp

import (
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

const (
	activeNarrativeDisplayBytes   = 256 * 1024
	activeNarrativeRetentionSlack = 16 * 1024
	activeNarrativePromotionBatch = 4 * 1024
	narrativeOmissionMarker       = "[Earlier narrative omitted]\n"
)

func boundedNarrativeDisplay(text string) string {
	if len(text) <= activeNarrativeDisplayBytes {
		return text
	}
	return narrativeOmissionMarker + text[narrativeTailStart(text, activeNarrativeDisplayBytes):]
}

func narrativeTailStart(text string, displayBytes int) int {
	start := len(text) - displayBytes + len(narrativeOmissionMarker)
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return start
}

// Reclaim some headroom at once so appending a small delta can reuse the
// rendered prefix. Prefer a nearby paragraph boundary outside fenced code.
func activeNarrativeTailStart(raw string) int {
	start := narrativeTailStart(raw, activeNarrativeDisplayBytes-activeNarrativeRetentionSlack)
	searchEnd := min(len(raw), start+activeNarrativeRetentionSlack/2)
	for boundary := range streamingMarkdownBoundariesBefore(raw, searchEnd) {
		if boundary >= start {
			return boundary
		}
	}
	return start
}

type activeNarrativeBuffer struct {
	stablePrefixRaw string
	tailRaw         string
	version         uint64
	streamID        uint64

	cachedVersion    uint64
	cachedBlockID    string
	cachedAligned    bool
	cachedWidth      int
	cachedThemeKey   string
	cachedRolePrefix string
	cachedRoleStyle  tuikit.LineStyle
	cachedRows       []RenderedRow
}

var activeNarrativeStreamID atomic.Uint64

func (b *activeNarrativeBuffer) SetText(text string) string {
	if b == nil {
		return ""
	}
	text = boundedNarrativeDisplay(normalizeNarrativeLineEndings(text))
	stableRaw, tailRaw := splitStableStreamingMarkdown(text)
	if b.stablePrefixRaw != stableRaw || b.tailRaw != tailRaw {
		b.stablePrefixRaw = stableRaw
		b.tailRaw = tailRaw
		b.version++
	}
	return text
}

func (b *activeNarrativeBuffer) Append(text string) string {
	if b == nil || text == "" {
		return b.Text()
	}
	text = normalizeNarrativeLineEndings(text)
	raw := b.stablePrefixRaw + b.tailRaw + text
	stableBytes := len(b.stablePrefixRaw)
	if len(raw) > activeNarrativeDisplayBytes {
		start := activeNarrativeTailStart(raw)
		raw = narrativeOmissionMarker + raw[start:]
		stableBytes -= start
		// Only the start moves when clipping stable text. Keep its known end
		// boundary so subsequent appends only scan the unstable suffix.
		if stableBytes > 0 {
			stableBytes += len(narrativeOmissionMarker)
		} else {
			stableBytes = 0
		}
	}
	// Small paragraph promotions also invalidate the exact prefix cache.
	// Batch them once reparsing the existing prefix becomes expensive.
	minimumPromotion := 1
	if stableBytes >= activeNarrativeDisplayBytes/2 {
		minimumPromotion = activeNarrativePromotionBatch
	}
	if len(raw)-stableBytes >= minimumPromotion {
		promoted, _ := splitStableStreamingMarkdownContinuation(raw[stableBytes:], stableBytes > 0)
		if len(promoted) >= minimumPromotion {
			stableBytes += len(promoted)
		}
	}
	b.stablePrefixRaw = raw[:stableBytes]
	b.tailRaw = raw[stableBytes:]
	b.version++
	return raw
}

// Seal promotes the complete raw tail into the stable Glamour prefix. It is a
// presentation boundary only; canonical narrative identity and text remain
// owned by the surrounding SubagentEvent.
func (b *activeNarrativeBuffer) Seal() bool {
	if b == nil || b.tailRaw == "" {
		return false
	}
	b.stablePrefixRaw += b.tailRaw
	b.tailRaw = ""
	b.version++
	return true
}

func (b *activeNarrativeBuffer) clearCachedRows() {
	if b == nil {
		return
	}
	b.cachedVersion = 0
	b.cachedBlockID = ""
	b.cachedAligned = false
	b.cachedWidth = 0
	b.cachedThemeKey = ""
	b.cachedRolePrefix = ""
	b.cachedRoleStyle = tuikit.LineStyleDefault
	b.cachedRows = nil
}

func (b *activeNarrativeBuffer) HasTail() bool {
	return b != nil && b.tailRaw != ""
}

func (b *activeNarrativeBuffer) Text() string {
	if b == nil {
		return ""
	}
	return b.stablePrefixRaw + b.tailRaw
}

func (b *activeNarrativeBuffer) Empty() bool {
	return b == nil || b.stablePrefixRaw == "" && b.tailRaw == ""
}

func (b *activeNarrativeBuffer) CacheKey() string {
	if b == nil {
		return "active:0"
	}
	return "active:" +
		streamingNarrativeRendererVersion + ":" +
		strconv.FormatUint(b.version, 10) + ":" +
		strconv.Itoa(len(b.stablePrefixRaw)) + ":" +
		strconv.Itoa(len(b.tailRaw))
}

func (b *activeNarrativeBuffer) streamKey() string {
	if b == nil {
		return ""
	}
	if b.streamID == 0 {
		b.streamID = activeNarrativeStreamID.Add(1)
	}
	return "active-narrative:" + strconv.FormatUint(b.streamID, 10)
}

func (b *activeNarrativeBuffer) RenderRows(blockID, rolePrefix string, roleStyle tuikit.LineStyle, ctx BlockRenderContext) []RenderedRow {
	return b.RenderRowsAtWidth(blockID, rolePrefix, roleStyle, ctx.Width, ctx)
}

func (b *activeNarrativeBuffer) RenderRowsAtWidth(blockID, rolePrefix string, roleStyle tuikit.LineStyle, width int, ctx BlockRenderContext) []RenderedRow {
	return b.rowsAtWidth(blockID, rolePrefix, roleStyle, width, ctx, false)
}

func (b *activeNarrativeBuffer) rowsAtWidth(blockID, rolePrefix string, roleStyle tuikit.LineStyle, width int, ctx BlockRenderContext, aligned bool) []RenderedRow {
	if b == nil || strings.TrimSpace(b.stablePrefixRaw) == "" && strings.TrimSpace(b.tailRaw) == "" {
		return nil
	}
	if width <= 0 {
		width = ctx.Width
		if width <= 0 {
			width = 1
		}
	}
	themeKey := ctx.renderThemeKey()
	if b.cachedRows != nil &&
		b.cachedVersion == b.version && b.cachedAligned == aligned && b.cachedBlockID == blockID &&
		b.cachedWidth == width &&
		b.cachedThemeKey == themeKey &&
		b.cachedRolePrefix == rolePrefix &&
		b.cachedRoleStyle == roleStyle {
		return b.cachedRows
	}

	rows := b.renderRows(blockID, rolePrefix, roleStyle, width, ctx)
	// Continuation gutters depend on layout, never on subsequent deltas
	// to a different message in the same Turn.
	if aligned {
		rows = alignParticipantNarrativeContinuationRows(rows, roleStyle)
	}
	b.cachedBlockID = blockID
	b.cachedAligned = aligned
	b.cachedVersion = b.version
	b.cachedWidth = width
	b.cachedThemeKey = themeKey
	b.cachedRolePrefix = rolePrefix
	b.cachedRoleStyle = roleStyle
	b.cachedRows = rows
	return rows
}

func (b *activeNarrativeBuffer) renderRows(blockID, rolePrefix string, roleStyle tuikit.LineStyle, width int, ctx BlockRenderContext) []RenderedRow {
	raw := b.Text()
	kind := TextAssistant
	policy := MarkdownStableTail
	mode := RenderStream
	if !b.HasTail() {
		mode = RenderFinal
		policy = MarkdownFull
	}
	if roleStyle == tuikit.LineStyleReasoning {
		kind = TextReasoning
		policy = MarkdownNone
	}
	rows := RenderTextWithContext(ctx, TextRenderRequest{
		Kind:            kind,
		Mode:            mode,
		MarkdownPolicy:  policy,
		Raw:             raw,
		Prefix:          rolePrefix,
		Width:           width,
		BlockID:         blockID,
		StreamKey:       b.streamKey(),
		LineStyle:       roleStyle,
		StablePrefixRaw: b.stablePrefixRaw,
		TailRaw:         b.tailRaw,
	}).Rows
	if kind == TextReasoning && b.HasTail() {
		for i := range rows {
			rows[i].activeTail = true
		}
	}
	return rows
}
