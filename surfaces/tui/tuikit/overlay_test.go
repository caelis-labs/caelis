package tuikit

import (
	"image/color"
	"strings"
	"sync"
	"testing"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

func TestRenderBreadcrumbKeepsCurrentStepOnOneLine(t *testing.T) {
	for _, tc := range []struct {
		width int
		want  string
	}{
		{40, "/connect › 自定义 › Models"},
		{16, "/conne… › Models"},
		{6, "Models"},
	} {
		got := ansi.Strip(RenderBreadcrumb(DefaultTheme(), tc.width, []string{"/connect", "自定义"}, "Models"))
		if got != tc.want || ansi.StringWidth(got) > tc.width {
			t.Errorf("breadcrumb at %d columns = %q, want %q", tc.width, got, tc.want)
		}
	}
}

func TestPaintLineBackgroundPreservesTerminalDefault(t *testing.T) {
	line := lipgloss.NewStyle().Foreground(lipgloss.Color("#242a35")).Render("readable on a light terminal")
	line += lipgloss.NewStyle().Background(lipgloss.Color("#f0f0f0")).Render(" selected")
	for _, background := range []color.Color{nil, lipgloss.NewStyle().GetBackground()} {
		if got := PaintLineBackground(line, ansi.StringWidth(line), background); got != line {
			t.Fatalf("terminal background replaced by explicit paint: %q", got)
		}
	}
}

func TestRenderResponsiveOverlayFrame_Borderless(t *testing.T) {
	theme := DefaultTheme()
	frame := RenderResponsiveOverlayFrame(theme, ResponsiveOverlayFrameModel{
		Body:      []string{"option 1", "option 2"},
		Width:     40,
		UseBorder: false,
	})
	plain := ansi.Strip(frame)
	if strings.ContainsAny(plain, "╭╮╰╯┌┐└┘│─") {
		t.Fatalf("borderless overlay should not render chrome, got %q", plain)
	}
	if !strings.Contains(plain, "option 1") || !strings.Contains(plain, "option 2") {
		t.Fatalf("expected body content, got %q", plain)
	}
}

func TestOverlayCenter_PlacesInMiddle(t *testing.T) {
	// 10x10 screen
	base := strings.Repeat(strings.Repeat(" ", 10)+"\n", 9) + strings.Repeat(" ", 10)
	overlay := "hello"

	result := OverlayCenter(base, overlay, 10, 10)
	lines := strings.Split(result, "\n")
	if len(lines) < 10 {
		t.Fatalf("expected 10 lines, got %d", len(lines))
	}
	// The overlay should be roughly in the middle (row ~4-5)
	found := false
	for _, line := range lines {
		if strings.Contains(line, "hello") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("overlay content not found in result")
	}
}

func TestOverlayCenterPreservesBaseOutsideOpaqueRectangle(t *testing.T) {
	const (
		width  = 24
		height = 5
	)
	baseLine := "abcdefghijklmnopqrstuvwx"
	base := strings.Repeat(baseLine+"\n", height-1) + baseLine
	overlay := strings.Join([]string{
		"╭──────╮",
		"│ card",
		"╰──────╯",
	}, "\n")

	result := ansi.Strip(OverlayCenter(base, overlay, width, height))
	lines := strings.Split(result, "\n")
	overlayWidth := lipgloss.Width("╭──────╮")
	startX := (width - overlayWidth) / 2
	for row, overlayLine := range strings.Split(overlay, "\n") {
		screenRow := 1 + row
		opaqueLine := overlayLine + strings.Repeat(" ", overlayWidth-lipgloss.Width(overlayLine))
		want := baseLine[:startX] + opaqueLine + baseLine[startX+overlayWidth:]
		if lines[screenRow] != want {
			t.Fatalf("composited row %d = %q, want %q", screenRow, lines[screenRow], want)
		}
	}
	if lines[0] != baseLine || lines[4] != baseLine {
		t.Fatalf("rows outside overlay changed: %#v", lines)
	}
}

func TestOverlayCenterPreservesANSIStylesAndWideCellsAtBothSides(t *testing.T) {
	const width = 30
	baseForeground := lipgloss.Color("#d06c75")
	overlayBackground := lipgloss.Color("#20283a")
	baseLine := lipgloss.NewStyle().Foreground(baseForeground).Render("左侧文字 keep colors 右侧文字 remain")
	overlayLine := lipgloss.NewStyle().Background(overlayBackground).Width(12).Render("浮层")

	result := OverlayCenter(baseLine, overlayLine, width, 1)
	screen := uv.NewScreenBuffer(width, 1)
	screen.Method = ansi.GraphemeWidth
	uv.NewStyledString(result).Draw(screen, screen.Bounds())
	startX := (width - lipgloss.Width(overlayLine)) / 2
	for _, x := range []int{0, width - 1} {
		cell := screen.CellAt(x, 0)
		if cell == nil || !sameColor(cell.Style.Fg, baseForeground) {
			t.Fatalf("base foreground at x=%d = %v, want %v: %q", x, cell, baseForeground, result)
		}
	}
	for x := startX; x < startX+lipgloss.Width(overlayLine); x++ {
		cell := screen.CellAt(x, 0)
		if cell != nil && cell.Width == 0 {
			continue
		}
		if cell == nil || !sameColor(cell.Style.Bg, overlayBackground) {
			t.Fatalf("overlay background at x=%d = %v, want %v: %q", x, cell, overlayBackground, result)
		}
	}
	plain := ansi.Strip(result)
	left := ansi.Cut(plain, 0, startX)
	right := ansi.Cut(plain, startX+lipgloss.Width(overlayLine), width)
	if !strings.Contains(left, "左侧") || !strings.Contains(right, "右侧") {
		t.Fatalf("wide base text did not survive outside overlay: %q", plain)
	}
}

func TestRenderResponsiveOverlayFramePaintsCompleteSurface(t *testing.T) {
	theme := DefaultTheme()
	theme.ModalBg = lipgloss.Color("#20283a")
	theme.InvalidateTokens()
	frame := RenderResponsiveOverlayFrame(theme, ResponsiveOverlayFrameModel{
		Body: []string{
			theme.TitleStyle().Render("Subagents"),
			"",
			theme.TextStyle().Bold(true).Render("  orbit       ") +
				theme.MutedTextStyle().Render("grok [none]   "),
		},
		Width:     32,
		UseBorder: true,
	})

	frameWidth := lipgloss.Width(frame)
	frameHeight := strings.Count(frame, "\n") + 1
	screen := uv.NewScreenBuffer(frameWidth, frameHeight)
	uv.NewStyledString(frame).Draw(screen, screen.Bounds())
	for y := 0; y < frameHeight; y++ {
		for x := 0; x < frameWidth; x++ {
			cell := screen.CellAt(x, y)
			if cell == nil || !sameColor(cell.Style.Bg, theme.ModalBg) {
				t.Fatalf("overlay surface cell (%d,%d) background = %v, want %v", x, y, cell, theme.ModalBg)
			}
		}
	}
}

var overlayCenterBenchmarkSink string

func BenchmarkOverlayCenterStreaming(b *testing.B) {
	const (
		width  = 180
		height = 24
	)
	theme := DefaultTheme()
	theme.ModalBg = lipgloss.Color("#20283a")
	theme.InvalidateTokens()
	baseStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#d06c75")).Width(width)
	baseRows := make([]string, height+1)
	for index := range baseRows {
		marker := "streaming transcript ANSI 中文 emoji 🧭 row "
		if index%2 == 0 {
			marker = "updated transcript colors 保持清晰 row "
		}
		baseRows[index] = baseStyle.Render(ansi.Truncate(marker+strings.Repeat("0123456789", 20), width, ""))
	}
	bases := []string{
		strings.Join(baseRows[:height], "\n"),
		strings.Join(baseRows[1:], "\n"),
	}
	overlayBody := make([]string, 0, 14)
	overlayBody = append(overlayBody, theme.TitleStyle().Render("Subagents"), "")
	for range 10 {
		overlayBody = append(overlayBody, theme.TextStyle().Render("  • overlay-ux-review  [orbit]  inspect floating composition"))
	}
	overlayBody = append(overlayBody, "", theme.HelpHintTextStyle().Render("↑↓ select  Enter open  Esc close"))
	overlay := RenderResponsiveOverlayFrame(theme, ResponsiveOverlayFrameModel{
		Body:      overlayBody,
		Width:     120,
		UseBorder: true,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		overlayCenterBenchmarkSink = OverlayCenter(bases[index%len(bases)], overlay, width, height)
	}
}

func sameColor(left color.Color, right color.Color) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftR, leftG, leftB, leftA := left.RGBA()
	rightR, rightG, rightB, rightA := right.RGBA()
	return leftR == rightR && leftG == rightG && leftB == rightB && leftA == rightA
}

func TestBackgroundFramePainterMatchesPaintLineBackground(t *testing.T) {
	var painter BackgroundFramePainter
	fg := lipgloss.NewStyle().Foreground(lipgloss.Color("#cdd6f4"))
	sel := lipgloss.NewStyle().Foreground(lipgloss.Color("#1e1e2e")).Background(lipgloss.Color("#89b4fa"))
	bgDark := lipgloss.Color("#1e1e2e")
	bgLight := lipgloss.Color("#eff1f5")

	baseLines := []string{
		fg.Render("· 标题 👩‍💻 ") + sel.Render("selected") + fg.Render(" tail"),
		fg.Render("  line two with link " + ansi.SetHyperlink("https://example.com") + "docs" + ansi.ResetHyperlink()),
		strings.Repeat(" ", 48),
		fg.Render("> typing draft"),
	}
	editedLines := append([]string(nil), baseLines...)
	editedLines[3] = fg.Render("> typing draft!")
	scrolledLines := []string{baseLines[1], baseLines[2], editedLines[3], fg.Render("status footer")}

	cases := []struct {
		name  string
		block string
		width int
		bg    color.Color
	}{
		{"initial_dark", strings.Join(baseLines, "\n"), 48, bgDark},
		{"single_line_edit", strings.Join(editedLines, "\n"), 48, bgDark},
		{"scrolled_frame", strings.Join(scrolledLines, "\n"), 48, bgDark},
		{"width_change", strings.Join(scrolledLines, "\n"), 64, bgDark},
		{"theme_bg_change", strings.Join(scrolledLines, "\n"), 64, bgLight},
		{"no_color_bg", strings.Join(scrolledLines, "\n"), 64, lipgloss.NoColor{}},
		{"unclosed_ansi_fallback", "\x1b[38;2;243;139;168munclosed line 1\ncontinues line 2\x1b[0m", 48, bgDark},
		{"recover_after_fallback", strings.Join(baseLines, "\n"), 48, bgDark},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := painter.PaintFrame(tc.block, tc.width, tc.bg)
			want := PaintLineBackground(tc.block, tc.width, tc.bg)
			if got != want {
				t.Fatalf("PaintFrame diverged from PaintLineBackground:\n got=%q\nwant=%q", got, want)
			}
			lineCount := strings.Count(tc.block, "\n") + 1
			if len(painter.prev) > lineCount {
				t.Fatalf("line cache grew past frame height: cached=%d lines=%d", len(painter.prev), lineCount)
			}
		})
	}
}

func TestBackgroundFramePainterTruncatedEscapeSequencesMatchPaintLineBackground(t *testing.T) {
	bg := lipgloss.Color("#1e1e2e")
	cases := []struct {
		name  string
		block string
	}{
		{"truncated_esc", "line1\x1b\n[31mred\x1b[0m"},
		{"truncated_csi_prefix", "line1\x1b[\n31mred\x1b[0m"},
		{"truncated_csi_params", "line1\x1b[38;2;255\n;0;0mred\x1b[0m"},
		{"truncated_osc8", "line1\x1b]8;;https://example.com\nnext\x07after"},
		{"truncated_osc8_before_semicolon", "line1\x1b]8\n;;https://example.com\x07link\x1b]8;;\x07"},
		{"truncated_osc0", "line1\x1b]0;title\nnext\x07visible"},
		{"truncated_osc_trailing_esc", "line1\x1b]8;;https://example.com\x1b\n\\link\x1b]8;;\x1b\\"},
		{"unclosed_osc8", "line1\x1b]8;;https://example.com\x07link\nstill linked\x1b]8;;\x07"},
		{"truncated_dcs", "line1\x1bP1$r\nnext\x1b\\"},
		{"truncated_apc", "line1\x1b_Ga=T\nnext\x1b\\"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var painter BackgroundFramePainter
			// Run twice so a mis-cached first frame would also poison the second frame.
			for pass := range 2 {
				got := painter.PaintFrame(tc.block, 48, bg)
				want := PaintLineBackground(tc.block, 48, bg)
				if got != want {
					t.Fatalf("pass %d PaintFrame diverged from PaintLineBackground:\n got=%q\nwant=%q", pass, got, want)
				}
				if len(painter.prev) != 0 {
					t.Fatalf("pass %d mis-cached non-independent frame: cached=%d", pass, len(painter.prev))
				}
			}
		})
	}
}

func TestPaintSurfacePoolChangingDimensions(t *testing.T) {
	tall := surfaceBufferForSize(nil, 32, 1024)
	wide := surfaceBufferForSize(tall, 240, 1)
	if wide == tall || tall.Width() != 32 || tall.Height() != 1024 {
		t.Fatal("changing aspect ratio resized the old rows in place")
	}
	if wide.Width() != 240 || wide.Height() != 1 || cap(wide.Lines) != 1 {
		t.Fatal("single line retained the tall surface")
	}
	if surfaceBufferForSize(wide, 240, 1) != wide {
		t.Fatal("same-size paint failed to reuse the buffer")
	}
}

func TestPaintSurfacePoolConcurrentSafety(t *testing.T) {
	bg := lipgloss.Color("#1e1e2e")
	edge := lipgloss.Color("#89b4fa")
	block := lipgloss.NewStyle().Foreground(lipgloss.Color("#cdd6f4")).Render("func main() {\n\tprintln(\"中文\")\n}")
	wantBg := PaintLineBackground(block, 40, bg)
	wantCode := PaintCodeBlock(block, 40, bg, edge)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				if got := PaintLineBackground(block, 40, bg); got != wantBg {
					t.Errorf("concurrent PaintLineBackground mismatch")
				}
				if got := PaintCodeBlock(block, 40, bg, edge); got != wantCode {
					t.Errorf("concurrent PaintCodeBlock mismatch")
				}
			}
		}()
	}
	wg.Wait()
}
