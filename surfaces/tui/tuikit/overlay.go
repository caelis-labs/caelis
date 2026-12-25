package tuikit

import (
	"image/color"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// ---------------------------------------------------------------------------
// Overlay primitives — unified frame, z-order, and ESC-layer-close helpers.
//
// Composer suggestions are plain rows. Centered panels use a uniform
// background, while subagent workspaces can retain a border.
//
// Z-order is managed by the caller (overlay_state.go); these primitives
// only handle rendering of a single overlay layer.
// ---------------------------------------------------------------------------

// ResponsiveOverlayFrameModel renders overlay body lines with optional border chrome.
type ResponsiveOverlayFrameModel struct {
	Body      []string
	Width     int
	UseBorder bool
}

// RenderResponsiveOverlayFrame renders overlay content with border chrome only when requested.
func RenderResponsiveOverlayFrame(theme Theme, m ResponsiveOverlayFrameModel) string {
	width := maxInt(20, m.Width)
	body := strings.Join(m.Body, "\n")
	tok := theme.Tokens()
	box := tok.OverlayBg
	if m.UseBorder {
		box = box.BorderStyle(lipgloss.RoundedBorder()).
			BorderForeground(tok.OverlayBorder.GetForeground()).
			BorderBackground(tok.OverlayBg.GetBackground()).
			Padding(0, 1).
			Width(width)
	} else {
		box = box.Width(width)
	}
	frame := box.Render(body)
	return paintBlockBackground(frame, lipgloss.Width(frame), tok.OverlayBg.GetBackground())
}

// RenderBreadcrumb lays out a single-line path and reserves space for the
// current step before truncating its ancestors.
func RenderBreadcrumb(theme Theme, width int, ancestors []string, current string) string {
	if width <= 0 {
		return ""
	}
	const separator = " › "
	current = ansi.Truncate(current, width, "…")
	step := theme.TitleStyle().Render(current)
	ancestorWidth := width - ansi.StringWidth(current) - ansi.StringWidth(separator)
	if len(ancestors) == 0 || ancestorWidth <= 0 {
		return step
	}
	trail := ansi.Truncate(strings.Join(ancestors, separator), ancestorWidth, "…")
	return theme.HelpHintTextStyle().Render(trail+separator) + step
}

// PaintLineBackground makes background paint survive nested ANSI resets. It
// fills only transparent cells, preserving explicit backgrounds such as text
// selection and inline code.
func PaintLineBackground(line string, width int, background color.Color) string {
	if width <= 0 || background == nil {
		return line
	}
	return paintBlockBackground(line, width, background)
}

// paintBlockBackground canonicalizes the final physical cells rather than
// relying on an outer ANSI background surviving resets from nested styles.
// Explicit cell backgrounds remain authoritative.
func paintBlockBackground(block string, width int, background color.Color) string {
	return paintSurface(block, width, background, nil)
}

// PaintCodeBlock tints the first cell instead of inserting a copyable
// border or shifting source columns. Explicit token backgrounds win.
func PaintCodeBlock(block string, width int, background, edge color.Color) string {
	return paintSurface(block, width, background, edge)
}

const maxPooledSurfaceCells = 512 * 128

var surfaceBufferPool = sync.Pool{
	New: func() any {
		screen := uv.NewScreenBuffer(1, 1)
		screen.Method = ansi.GraphemeWidth
		return &screen
	},
}

func acquireSurfaceBuffer(width, height int) *uv.ScreenBuffer {
	screen := surfaceBufferPool.Get().(*uv.ScreenBuffer)
	screen.Resize(width, height)
	screen.Method = ansi.GraphemeWidth
	return screen
}

func releaseSurfaceBuffer(screen *uv.ScreenBuffer) {
	if screen == nil {
		return
	}
	if screen.Width()*screen.Height() <= maxPooledSurfaceCells {
		surfaceBufferPool.Put(screen)
	}
}

func paintSurfaceWithBuffer(screen *uv.ScreenBuffer, block string, lines []string, width int, background, edge color.Color) string {
	screen.Resize(width, len(lines))
	screen.Method = ansi.GraphemeWidth
	uv.NewStyledString(block).Draw(screen, screen.Bounds())
	for y := range len(lines) {
		for x := 0; x < width; x++ {
			cell := screen.CellAt(x, y)
			if cell != nil && cell.Style.Bg == nil {
				cell.Style.Bg = background
				if x == 0 && edge != nil {
					cell.Style.Bg = edge
				}
			}
		}
	}
	for y := range lines {
		lines[y] = screen.Line(y).Render()
	}
	return strings.Join(lines, "\n")
}

func paintSurface(block string, width int, background, edge color.Color) string {
	if width <= 0 || background == nil {
		return block
	}
	// Lipgloss returns NoColor for an inherited terminal background. Painting
	// that sentinel into physical cells would convert transparency to black.
	if _, ok := background.(lipgloss.NoColor); ok {
		return block
	}
	lines := strings.Split(block, "\n")
	screen := acquireSurfaceBuffer(width, len(lines))
	defer releaseSurfaceBuffer(screen)
	return paintSurfaceWithBuffer(screen, block, lines, width, background, edge)
}

// BackgroundFramePainter paints full-screen named-theme backgrounds while
// reusing a single-row cell buffer and a bounded previous-frame line cache.
// Lines that leave ANSI SGR or OSC 8 state open fall back to full-surface
// painting so cross-line escape state matches PaintLineBackground exactly.
type BackgroundFramePainter struct {
	width   int
	hasBg   bool
	bgRGBA  [4]uint32
	lineBuf uv.ScreenBuffer
	prev    map[string]string
	next    map[string]string
}

// PaintFrame paints background onto transparent cells across every line of a
// fullscreen frame. It is not safe for concurrent use without external locking.
func (p *BackgroundFramePainter) PaintFrame(block string, width int, background color.Color) string {
	if p == nil || width <= 0 || background == nil {
		return PaintLineBackground(block, width, background)
	}
	if _, ok := background.(lipgloss.NoColor); ok {
		return block
	}
	r, g, b, a := background.RGBA()
	rgba := [4]uint32{r, g, b, a}
	if p.width != width || !p.hasBg || p.bgRGBA != rgba {
		p.width = width
		p.hasBg = true
		p.bgRGBA = rgba
		clear(p.prev)
		clear(p.next)
	}
	lines := strings.Split(block, "\n")
	if p.prev == nil {
		p.prev = make(map[string]string, len(lines))
	}
	if p.next == nil {
		p.next = make(map[string]string, len(lines))
	} else {
		clear(p.next)
	}
	if p.lineBuf.RenderBuffer == nil || p.lineBuf.Width() != width || p.lineBuf.Height() != 1 {
		p.lineBuf = uv.NewScreenBuffer(width, 1)
		p.lineBuf.Method = ansi.GraphemeWidth
	}
	paintedLines := make([]string, len(lines))
	for i, line := range lines {
		if painted, ok := p.prev[line]; ok {
			paintedLines[i] = painted
			p.next[line] = painted
			continue
		}
		if painted, ok := p.next[line]; ok {
			paintedLines[i] = painted
			continue
		}
		if lineLeavesANSIStateOpen(line) {
			clear(p.prev)
			clear(p.next)
			return PaintLineBackground(block, width, background)
		}
		painted := paintSingleLineWithBuffer(&p.lineBuf, line, width, background)
		paintedLines[i] = painted
		p.next[line] = painted
	}
	p.prev, p.next = p.next, p.prev
	return strings.Join(paintedLines, "\n")
}

func paintSingleLineWithBuffer(screen *uv.ScreenBuffer, line string, width int, background color.Color) string {
	uv.NewStyledString(line).Draw(screen, screen.Bounds())
	for x := 0; x < width; x++ {
		cell := screen.CellAt(x, 0)
		if cell != nil && cell.Style.Bg == nil {
			cell.Style.Bg = background
		}
	}
	return screen.Line(0).Render()
}

func lineLeavesANSIStateOpen(line string) bool {
	if strings.IndexByte(line, ansi.ESC) < 0 &&
		strings.IndexByte(line, ansi.CSI) < 0 &&
		strings.IndexByte(line, ansi.OSC) < 0 {
		return false
	}
	p := ansi.GetParser()
	defer ansi.PutParser(p)
	var style uv.Style
	var link uv.Link
	var state byte
	for rest := line; len(rest) > 0; {
		seq, _, n, nextState := ansi.DecodeSequence(rest, state, p)
		switch {
		case ansi.HasCsiPrefix(seq) && p.Command() == 'm':
			uv.ReadStyle(p.Params(), &style)
		case ansi.HasOscPrefix(seq) && p.Command() == 8:
			uv.ReadLink(p.Data(), &link)
		}
		rest, state = rest[n:], nextState
	}
	return !style.IsZero() || !link.IsZero()
}

// ---------------------------------------------------------------------------
// Overlay positioning helpers
// ---------------------------------------------------------------------------

// OverlayCenter places an overlay centered on the screen. The base is the
// full-screen content, overlay is the rendered modal.
func OverlayCenter(base string, overlay string, screenWidth, screenHeight int) string {
	return OverlayAt(base, overlay, screenWidth, screenHeight, maxInt(0, (screenWidth-lipgloss.Width(overlay))/2), maxInt(0, (screenHeight-lipgloss.Height(overlay))/2))
}

// OverlayAt composes a bounded child surface at explicit terminal coordinates.
func OverlayAt(base, overlay string, screenWidth, screenHeight, startX, startY int) string {
	if overlay == "" || screenWidth <= 0 || screenHeight <= 0 {
		return base
	}
	overlayLines := strings.Split(overlay, "\n")
	baseLines := strings.Split(base, "\n")

	// Pad base to screen height.
	for len(baseLines) < screenHeight {
		baseLines = append(baseLines, "")
	}

	overlayWidth := 0
	for _, line := range overlayLines {
		if w := lipgloss.Width(line); w > overlayWidth {
			overlayWidth = w
		}
	}
	if overlayWidth > screenWidth {
		overlayWidth = screenWidth
	}

	compositor := newOverlayLineCompositor(screenWidth)
	startY = maxInt(0, startY)
	for i, overlayLine := range overlayLines {
		row := startY + i
		if row >= screenHeight {
			break
		}
		baseLines[row] = compositor.compose(baseLines[row], overlayLine, overlayWidth, startX)
	}

	return strings.Join(baseLines, "\n")
}

type overlayLineCompositor struct {
	screen uv.ScreenBuffer
	width  int
}

func newOverlayLineCompositor(width int) overlayLineCompositor {
	if width <= 0 {
		return overlayLineCompositor{}
	}
	screen := uv.NewScreenBuffer(width, 1)
	screen.Method = ansi.GraphemeWidth
	return overlayLineCompositor{screen: screen, width: width}
}

func (c overlayLineCompositor) compose(baseLine string, overlayLine string, overlayWidth int, startX int) string {
	if c.width <= 0 {
		return baseLine
	}
	startX = maxInt(0, startX)
	if startX >= c.width {
		return ansi.Truncate(baseLine, c.width, "")
	}
	overlayWidth = min(maxInt(0, overlayWidth), c.width-startX)

	c.screen.Clear()
	uv.NewStyledString(baseLine).Draw(c.screen, c.screen.Bounds())
	if overlayWidth > 0 {
		overlayBounds := uv.Rect(startX, 0, overlayWidth, 1)
		c.screen.ClearArea(overlayBounds)
		uv.NewStyledString(overlayLine).Draw(c.screen, overlayBounds)
	}
	return c.screen.Line(0).Render()
}
