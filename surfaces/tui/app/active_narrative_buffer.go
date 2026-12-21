package tuiapp

import (
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

const activeNarrativeDisplayBytes = 256 * 1024

func boundedNarrativeDisplay(text string) string {
	if len([]byte(text)) <= activeNarrativeDisplayBytes {
		return text
	}
	raw := []byte(text)
	start := len(raw) - activeNarrativeDisplayBytes
	for start < len(raw) && !utf8.RuneStart(raw[start]) {
		start++
	}
	return "[Earlier narrative omitted]\n" + string(raw[start:])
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

func (b *activeNarrativeBuffer) SetText(text string) {
	if b == nil {
		return
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	stableRaw, tailRaw := splitStableStreamingMarkdown(text)
	if b.stablePrefixRaw == stableRaw && b.tailRaw == tailRaw {
		return
	}
	bounded := boundedNarrativeDisplay(stableRaw + tailRaw)
	stableRaw, tailRaw = splitStableStreamingMarkdown(bounded)
	b.stablePrefixRaw = stableRaw
	b.tailRaw = tailRaw
	b.version++
}

func (b *activeNarrativeBuffer) Append(text string) {
	if b == nil || text == "" {
		return
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	combinedTail := b.tailRaw + text
	stableRaw, tailRaw := splitStableStreamingMarkdownContinuation(combinedTail, b.stablePrefixRaw != "")
	if strings.TrimSpace(stableRaw) != "" {
		b.stablePrefixRaw += stableRaw
		b.tailRaw = tailRaw
	} else {
		b.tailRaw = combinedTail
	}
	if len([]byte(b.stablePrefixRaw))+len([]byte(b.tailRaw)) > activeNarrativeDisplayBytes {
		bounded := boundedNarrativeDisplay(b.stablePrefixRaw + b.tailRaw)
		b.stablePrefixRaw, b.tailRaw = "", bounded
	}
	b.version++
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
