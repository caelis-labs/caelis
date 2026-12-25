package tuiapp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

func TestAssistantStreamingTailKeepsRawMarkdownAndSelectionPlane(t *testing.T) {
	raw := "**结论**：组合字 e\u0301、emoji 👩‍💻、[链接](https://example.com)"
	theme := tuikit.DefaultTheme()
	result := RenderText(TextRenderRequest{
		Kind:           TextAssistant,
		Mode:           RenderStream,
		MarkdownPolicy: MarkdownStableTail,
		Raw:            raw,
		Prefix:         "· ",
		Width:          160,
		BlockID:        "raw-tail-selection",
		Theme:          theme,
		LineStyle:      tuikit.LineStyleAssistant,
	})
	if result.GlamourCalls != 0 || result.InlineCalls != 0 {
		t.Fatalf("raw tail called Markdown renderers: Glamour=%d inline=%d", result.GlamourCalls, result.InlineCalls)
	}
	if got := joinRenderedPlain(result.Rows); got != "· "+raw {
		t.Fatalf("streaming plain = %q, want %q", got, "· "+raw)
	}
	for _, row := range result.Rows {
		if !row.activeTail {
			t.Fatalf("streaming raw row is not marked active: %#v", row)
		}
	}

	lines := []string{result.Rows[0].Plain}
	indents := []int{result.Rows[0].selectionIndent}
	start := textSelectionPoint{line: 0, col: indents[0]}
	end := textSelectionPoint{line: 0, col: displayColumns(lines[0])}
	if got := selectionTextFromLinesWithIndents(lines, indents, start, end); got != raw {
		t.Fatalf("selected tail = %q, want visible raw Markdown %q", got, raw)
	}
	if got := alignDisplayColumnToCharBoundary(raw, displayColumns("**结论**：组合字 e")+1); got < 0 || got > displayColumns(raw) {
		t.Fatalf("combining-grapheme selection column escaped visible range: %d", got)
	}
}

func TestAssistantSelectionAcrossFormattedPrefixAndRawTailCopiesVisibleText(t *testing.T) {
	theme := tuikit.DefaultTheme()
	stable := "# 已稳定\n \t\n"
	tail := strings.Repeat("**未完成** [链接](https://example.com) 👩‍💻 ", 12)
	raw := stable + tail
	stableRaw, tailRaw := splitStableStreamingMarkdown(raw)
	if stableRaw == "" || tailRaw == "" {
		t.Fatalf("test fixture did not split: stable=%q tail=%q", stableRaw, tailRaw)
	}
	ctx := BlockRenderContext{Width: 120, Theme: theme, ThemeKey: themeRenderCacheKey(theme)}
	rows := RenderTextWithContext(ctx, TextRenderRequest{
		Kind:            TextAssistant,
		Mode:            RenderStream,
		MarkdownPolicy:  MarkdownStableTail,
		Raw:             raw,
		Prefix:          "· ",
		Width:           ctx.Width,
		BlockID:         "mixed-selection",
		LineStyle:       tuikit.LineStyleAssistant,
		StablePrefixRaw: stableRaw,
		TailRaw:         tailRaw,
	}).Rows
	rows = alignParticipantNarrativeContinuationRows(rows, tuikit.LineStyleAssistant)
	if len(rows) < 3 {
		t.Fatalf("mixed renderer rows = %#v, want prefix, boundary, and tail", rows)
	}
	plain := make([]string, len(rows))
	indents := make([]int, len(rows))
	for i, row := range rows {
		plain[i] = row.Plain
		indents[i] = row.selectionIndent
	}
	if !slices.Contains(plain, "") {
		t.Fatalf("visual paragraph separator leaked into copy plane: %#v", plain)
	}
	selected := selectionTextFromLinesWithIndents(
		plain,
		indents,
		textSelectionPoint{line: 0, col: indents[0]},
		textSelectionPoint{line: len(plain) - 1, col: displayColumns(plain[len(plain)-1])},
	)
	if !strings.HasPrefix(selected, "已稳定") {
		t.Fatalf("selection did not start from formatted prefix: %q", selected)
	}
	if strings.Contains(strings.Split(selected, "\n")[0], "#") {
		t.Fatalf("formatted prefix selection exposed source heading marker: %q", selected)
	}
	if !strings.Contains(selected, "**未完成**") || !strings.Contains(selected, "[链接](https://example.com)") {
		t.Fatalf("selection did not preserve visible raw tail: %q", selected)
	}
	if strings.Contains(selected, strings.Repeat(" ", 40)) {
		t.Fatalf("selection copied terminal-width separator padding: %q", selected)
	}
}

func TestCompletedAssistantFallsBackToCompatibleRenderedPrefix(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.DefaultTheme()
	stable := "# 已渲染前缀\n\n"
	tail := "**最终 tail** [链接](https://example.com)"
	raw := stable + tail
	prefixRows, _, _ := cachedStreamingNarrativePrefixRowsForKey(
		"fallback-compatible",
		"fallback-compatible",
		stable,
		"· ",
		tuikit.LineStyleAssistant,
		96,
		theme,
		nil,
	)
	if len(prefixRows) == 0 {
		t.Fatal("failed to seed rendered stable prefix")
	}

	rows := renderCompletedAssistantRows(TextRenderRequest{
		Raw:       raw,
		Prefix:    "· ",
		Width:     96,
		BlockID:   "fallback-compatible",
		Theme:     theme,
		LineStyle: tuikit.LineStyleAssistant,
	}, nil)
	assertRenderedRowsPrefixEqual(t, rows, prefixRows)
	if got := joinRenderedPlain(rows); !strings.Contains(got, "**最终 tail** [链接](https://example.com)") {
		t.Fatalf("fallback lost raw final suffix: %q", got)
	}
	for _, row := range rows {
		if row.activeTail {
			t.Fatalf("completed fallback retained active tail: %#v", row)
		}
	}
	glamourStreamingCache.Lock()
	_, retained := glamourStreamingCache.entries["fallback-compatible"]
	glamourStreamingCache.Unlock()
	if retained {
		t.Fatal("completed fallback retained streaming cache entry")
	}
}

func TestCompletedAssistantRejectsIncompatibleRenderedPrefix(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.DefaultTheme()
	_, _, _ = cachedStreamingNarrativePrefixRowsForKey(
		"fallback-incompatible",
		"fallback-incompatible",
		"# old prefix\n\n",
		"· ",
		tuikit.LineStyleAssistant,
		96,
		theme,
		nil,
	)
	const finalRaw = "# replacement\n\n**complete**"
	rows := renderCompletedAssistantRows(TextRenderRequest{
		Raw:       finalRaw,
		Prefix:    "· ",
		Width:     96,
		BlockID:   "fallback-incompatible",
		Theme:     theme,
		LineStyle: tuikit.LineStyleAssistant,
	}, nil)
	if got := joinRenderedPlain(rows); got != "· "+finalRaw {
		t.Fatalf("incompatible fallback reused stale prefix: got %q want raw %q", got, "· "+finalRaw)
	}
}

func TestStreamingNarrativeCacheIsBounded(t *testing.T) {
	clearGlamourCache()
	for i := range streamingNarrativeCacheMaxEntries + 17 {
		blockID := "bounded-" + strings.Repeat("x", i%5) + string(rune(i+1))
		storeStreamingNarrativeCacheEntry(blockID, streamingNarrativeCacheEntry{
			rendererVersion: streamingNarrativeRendererVersion,
			stableRaw:       "stable",
			renderedRows:    []RenderedRow{{Plain: blockID}},
		})
	}
	glamourStreamingCache.Lock()
	entries := len(glamourStreamingCache.entries)
	order := len(glamourStreamingCache.order)
	glamourStreamingCache.Unlock()
	if entries != streamingNarrativeCacheMaxEntries || order != streamingNarrativeCacheMaxEntries {
		t.Fatalf("stream cache sizes = entries:%d order:%d, want %d", entries, order, streamingNarrativeCacheMaxEntries)
	}
}

func TestCompletedNarrativeReleasesOnlyItsOwnStreamingPrefixCache(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.DefaultTheme()
	const blockID = "shared-transcript-block"
	activeBuffer := &activeNarrativeBuffer{}
	completedBuffer := &activeNarrativeBuffer{}
	activeKey := activeBuffer.streamKey()
	completedKey := completedBuffer.streamKey()
	if activeKey == completedKey {
		t.Fatalf("distinct narrative buffers share stream key %q", activeKey)
	}
	stable := "# current active prefix\n\n"
	prefixRows, _, _ := cachedStreamingNarrativePrefixRowsForKey(
		activeKey,
		blockID,
		stable,
		"· ",
		tuikit.LineStyleAssistant,
		96,
		theme,
		nil,
	)
	if len(prefixRows) == 0 {
		t.Fatal("failed to seed active narrative prefix cache")
	}

	_ = renderCompletedAssistantRows(TextRenderRequest{
		Raw:       "earlier completed narrative",
		Prefix:    "· ",
		Width:     96,
		BlockID:   blockID,
		StreamKey: completedKey,
		Theme:     theme,
		LineStyle: tuikit.LineStyleAssistant,
	}, nil)

	rows, calls, hit := cachedStreamingNarrativePrefixRowsForKey(
		activeKey,
		blockID,
		stable,
		"· ",
		tuikit.LineStyleAssistant,
		96,
		theme,
		nil,
	)
	if !hit || calls != 0 {
		t.Fatalf("completed sibling evicted active cache: hit=%v Glamour calls=%d", hit, calls)
	}
	assertRenderedRowsPrefixEqual(t, rows, prefixRows)
}

func TestActiveNarrativeReusesStablePrefixWhileRawTailGrows(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.DefaultTheme()
	var glamourCalls int
	ctx := BlockRenderContext{
		Width:                96,
		Theme:                theme,
		ThemeKey:             themeRenderCacheKey(theme),
		ObserveGlamourRender: func() { glamourCalls++ },
	}
	buffer := &activeNarrativeBuffer{
		stablePrefixRaw: "# cached prefix\n\n",
		tailRaw:         "raw **tail**",
		version:         1,
	}
	_ = buffer.RenderRowsAtWidth("stable-prefix-growth", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
	if glamourCalls != 1 {
		t.Fatalf("initial stable prefix Glamour calls = %d, want 1", glamourCalls)
	}
	buffer.Append(" grows")
	rows := buffer.RenderRowsAtWidth("stable-prefix-growth", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
	if glamourCalls != 1 {
		t.Fatalf("tail growth rerendered unchanged stable prefix: Glamour calls=%d", glamourCalls)
	}
	if got := joinRenderedPlain(rows); !strings.Contains(got, "raw **tail** grows") {
		t.Fatalf("tail growth not rendered from cache: %q", got)
	}
}

func TestActiveNarrativeFineGrainedChunksMatchFreshStableTailProjection(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.DefaultTheme()
	ctx := BlockRenderContext{
		Width:    72,
		Theme:    theme,
		ThemeKey: themeRenderCacheKey(theme),
	}
	raw := strings.Join([]string{
		"## 审查结论",
		"",
		"**具体问题**：长回答必须在流中保持稳定，不能依赖 Final 修复。",
		"",
		"1. Surface 只投影事件；",
		"2. Control 持有生命周期；",
		"3. 合法重复文本 haha 必须保留。",
		"",
		"```text",
		"token alpha",
		"token beta 中文",
		"```",
		"",
		strings.Repeat("尾部继续增长，Markdown 标记 **保持原样**。", 18),
	}, "\n")

	incremental := &activeNarrativeBuffer{}
	var accumulated strings.Builder
	for index, chunk := range fineGrainedNarrativeChunks(raw) {
		accumulated.WriteString(chunk)
		incremental.Append(chunk)
		if got := incremental.Text(); got != accumulated.String() {
			t.Fatalf("incremental text after chunk %d = %q, want %q", index, got, accumulated.String())
		}

		fresh := &activeNarrativeBuffer{}
		fresh.SetText(accumulated.String())
		incrementalRows := incremental.RenderRowsAtWidth("incremental-fine-stream", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
		freshRows := fresh.RenderRowsAtWidth("fresh-fine-stream", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
		if got, want := joinRenderedPlain(incrementalRows), joinRenderedPlain(freshRows); got != want {
			t.Fatalf("incremental projection diverged after chunk %d\n--- got ---\n%s\n--- want ---\n%s", index, got, want)
		}
	}
}

func fineGrainedNarrativeChunks(raw string) []string {
	runes := []rune(raw)
	chunks := make([]string, 0, (len(runes)+4)/5)
	for index := 0; index < len(runes); {
		size := 1 + index%7
		end := min(index+size, len(runes))
		chunks = append(chunks, string(runes[index:end]))
		index = end
	}
	return chunks
}

func TestViewportSelectionKeepsReleaseSnapshotAcrossStreamFinalization(t *testing.T) {
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 96, Height: 24})
	model = updated.(*Model)
	event := TranscriptEvent{
		Kind:          TranscriptEventNarrative,
		NarrativeKind: TranscriptNarrativeAssistant,
		Scope:         ACPProjectionMain,
		ScopeID:       "selection-stream-final",
		TurnID:        "selection-stream-final",
		MessageID:     "message-selection-stream-final",
		Actor:         "assistant",
		Text:          "**流式** [链接](https://example.com)",
	}
	model = applyTranscriptEventForTest(t, model, event)
	model.syncViewportContent()
	line := slices.IndexFunc(model.viewportPlainLines, func(line string) bool {
		return strings.Contains(line, "**流式**")
	})
	if line < 0 {
		t.Fatalf("raw stream row not found: %#v", model.viewportPlainLines)
	}
	indent := model.viewportSelectionIndents[line]
	model.selectionStart = textSelectionPoint{line: line, col: indent}
	model.selectionEnd = textSelectionPoint{line: line, col: displayColumns(model.viewportPlainLines[line])}
	wantSelection := "**流式** [链接](https://example.com)"
	if got := model.selectionText(); got != wantSelection {
		t.Fatalf("initial selection = %q, want %q", got, wantSelection)
	}
	visibleSnapshot := append([]string(nil), model.viewportPlainLines...)

	event.Text = "**流式** [链接](https://example.com) 已完成"
	event.Final = true
	model = applyTranscriptEventForTest(t, model, event)
	if !slices.Equal(model.viewportPlainLines, visibleSnapshot) {
		t.Fatalf("viewport changed under active selection\n before=%#v\n  after=%#v", visibleSnapshot, model.viewportPlainLines)
	}
	if got := model.selectionText(); got != wantSelection {
		t.Fatalf("selection changed under finalization: got %q want %q", got, wantSelection)
	}

	model.clearSelection()
	_ = model.flushPendingOffscreenViewportSync(time.Now().Add(time.Second))
	if slices.Equal(model.viewportPlainLines, visibleSnapshot) {
		t.Fatal("viewport did not publish finalized Glamour rows after selection cleared")
	}
	if got := strings.Join(model.viewportPlainLines, "\n"); strings.Contains(got, "**流式**") || !strings.Contains(got, "流式") || !strings.Contains(got, "链接") || !strings.Contains(got, "已完成") || strings.ContainsRune(got, '\a') {
		t.Fatalf("finalized viewport did not switch to Glamour output: %q", got)
	}
	block := requireMainACPTurnBlockForTest(t, model)
	for _, row := range block.Render(model.blockRenderContext(96)) {
		if row.activeTail {
			t.Fatalf("stream finalization left an active tail row: %#v", row)
		}
	}
}

func TestWindowResizeClearsDisplayColumnSelectionBeforeReflow(t *testing.T) {
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 96, Height: 24})
	model = updated.(*Model)
	model.viewportPlainLines = []string{"· **原始 Markdown** 👩‍💻"}
	model.viewportStyledLines = append([]string(nil), model.viewportPlainLines...)
	model.viewportSelectionIndents = []int{displayColumns("· ")}
	model.selectionStart = textSelectionPoint{line: 0, col: displayColumns("· ")}
	model.selectionEnd = textSelectionPoint{line: 0, col: displayColumns(model.viewportPlainLines[0])}

	updated, _ = model.Update(tea.WindowSizeMsg{Width: 48, Height: 24})
	model = updated.(*Model)
	if model.selectionStart.line >= 0 || model.selectionEnd.line >= 0 || model.selecting {
		t.Fatalf("resize retained stale display-column selection: start=%#v end=%#v", model.selectionStart, model.selectionEnd)
	}
}

func TestWindowHeightResizePreservesLogicalSelections(t *testing.T) {
	model := NewModel(Config{NoColor: true, NoAnimation: true})
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 96, Height: 24})
	model = updated.(*Model)
	model.viewportPlainLines = []string{"· rendered response"}
	model.viewportStyledLines = append([]string(nil), model.viewportPlainLines...)
	model.viewportSelectionIndents = []int{displayColumns("· ")}
	model.selecting = true
	model.selectionStart = textSelectionPoint{line: 0, col: displayColumns("· ")}
	model.selectionEnd = textSelectionPoint{line: 0, col: displayColumns(model.viewportPlainLines[0])}
	model.inputSelecting = true
	model.inputSelectionStart = textSelectionPoint{line: 0, col: 0}
	model.inputSelectionEnd = textSelectionPoint{line: 0, col: 4}
	model.fixedSelecting = true
	model.fixedSelectionArea = fixedSelectionFooter
	model.fixedSelectionStart = textSelectionPoint{line: 0, col: 0}
	model.fixedSelectionEnd = textSelectionPoint{line: 0, col: 4}
	model.subagentOutputOverlay = &subagentOutputOverlayState{
		selectStart: textSelectionPoint{line: 0, col: 0},
		selectEnd:   textSelectionPoint{line: 0, col: 4},
	}

	updated, _ = model.Update(tea.WindowSizeMsg{Width: 96, Height: 30})
	model = updated.(*Model)
	if !model.selecting || model.selectionStart != (textSelectionPoint{line: 0, col: 2}) || model.selectionEnd != (textSelectionPoint{line: 0, col: 19}) {
		t.Fatalf("height-only resize cleared viewport selection: selecting=%v start=%#v end=%#v", model.selecting, model.selectionStart, model.selectionEnd)
	}
	if !model.inputSelecting || model.inputSelectionStart != (textSelectionPoint{line: 0, col: 0}) || model.inputSelectionEnd != (textSelectionPoint{line: 0, col: 4}) {
		t.Fatalf("height-only resize cleared composer selection: selecting=%v start=%#v end=%#v", model.inputSelecting, model.inputSelectionStart, model.inputSelectionEnd)
	}
	if model.fixedSelecting || model.fixedSelectionArea != fixedSelectionNone || model.fixedSelectionStart.line >= 0 || model.fixedSelectionEnd.line >= 0 {
		t.Fatalf("height-only resize retained fixed-row selection: selecting=%v area=%q start=%#v end=%#v", model.fixedSelecting, model.fixedSelectionArea, model.fixedSelectionStart, model.fixedSelectionEnd)
	}
	if state := model.subagentOutputOverlay; state.selectStart.line >= 0 || state.selectEnd.line >= 0 {
		t.Fatalf("height-only resize retained overlay selection: start=%#v end=%#v", state.selectStart, state.selectEnd)
	}
}

func assertRenderedRowsVisuallyEqual(t *testing.T, width int, got, want []RenderedRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("row count mismatch: got=%d want=%d\n--- got ---\n%s\n--- want ---\n%s", len(got), len(want), joinRenderedPlain(got), joinRenderedPlain(want))
	}
	for i := range want {
		if got[i].Plain != want[i].Plain || got[i].BlockID != want[i].BlockID || got[i].PreWrapped != want[i].PreWrapped || got[i].activeTail != want[i].activeTail {
			t.Fatalf("row %d metadata/plain mismatch:\n got=%#v\nwant=%#v", i, got[i], want[i])
		}
		gotBuf := uv.NewScreenBuffer(width, 1)
		gotBuf.Method = ansi.GraphemeWidth
		uv.NewStyledString(got[i].Styled).Draw(gotBuf, gotBuf.Bounds())

		wantBuf := uv.NewScreenBuffer(width, 1)
		wantBuf.Method = ansi.GraphemeWidth
		uv.NewStyledString(want[i].Styled).Draw(wantBuf, wantBuf.Bounds())

		for x := range width {
			gc := gotBuf.CellAt(x, 0)
			wc := wantBuf.CellAt(x, 0)
			if (gc == nil) != (wc == nil) {
				t.Fatalf("row %d col %d nil mismatch: got=%v want=%v", i, x, gc, wc)
			}
			if gc != nil && !gc.Equal(wc) {
				t.Fatalf("row %d col %d cell mismatch:\n got=%#v\nwant=%#v\n gotStyled=%q\nwantStyled=%q", i, x, *gc, *wc, got[i].Styled, want[i].Styled)
			}
		}
	}
}

func TestStreamingMarkdownIncrementalPrefixMatchesFreshRenderAcrossConstructs(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	const width = 104

	blocks := []struct {
		name string
		raw  string
	}{
		{"para", "Paragraph text with **bold** and `code` and 中文.\n\n"},
		{"heading", "## Section Heading 标题\n\n"},
		{"gocode", "```go\nfunc f(x int) int { return x + 1 }\n```\n\n"},
		{"plaincode", "```text\n[not-a-ref]: ignored\n- not-a-list\n```\n\n"},
		{"ulist", "- item one\n- item two\n\n"},
		{"olist", "1. first\n2. second\n\n"},
		{"task", "- [x] done\n- [ ] todo\n\n"},
		{"quote", "> quoted text\n\n"},
		{"list_quote", "- one\n\n  > quoted text\n\n"},
		{"list_fence", "- one\n\n  ~~~text\n  code\n  ~~~\n\n"},
		{"list_plain_end", "- one\n\n  > quoted text\n\n- two\n\n"},
		{"list_nested", "- one\n  - two\n    - three\n\n"},
		{"table", "| Col1 | Col2 |\n|---|---|\n| a | b |\n\n"},
		{"hr", "---\n\n"},
		{"html", "<div>html</div>\n\n"},
		{"empty_fence", "Intro.\n\n~~~\n~~~\n\n"},
		{"empty_heading", "Intro.\n\n##\n\n"},
	}

	for _, first := range blocks {
		for _, second := range blocks {
			key := "pair-" + first.name + "-" + second.name
			t.Run(key, func(t *testing.T) {
				seed, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", first.raw, "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				if len(seed) == 0 {
					t.Fatal("seed prefix empty")
				}
				combined := first.raw + second.raw
				got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", combined, "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				want := glamourNarrativeRowsWithThemeKey("blk", combined, "· ", tuikit.LineStyleAssistant, width, theme, themeKey)
				assertRenderedRowsVisuallyEqual(t, width, got, want)
			})
		}
	}

	crossBlockCases := []struct {
		name   string
		chunks []string
	}{
		{
			name:   "loose_ordered_list",
			chunks: []string{"1. alpha\n\n", "1. beta\n\n", "1. gamma\n\n"},
		},
		{
			name:   "indented_list_continuation",
			chunks: []string{"- item one\n\n", "  continued paragraph\n\n", "  - nested bullet\n\n", "after list paragraph\n\n"},
		},
		{
			name:   "definition_list",
			chunks: []string{"Term\n\n", ": Definition body\n\n"},
		},
		{
			name:   "backward_link_ref_definition",
			chunks: []string{"See [the docs][ref] now.\n\n", "Middle paragraph.\n\n", "[ref]: https://example.com/docs\n\n"},
		},
		{
			name:   "forward_link_ref_definition",
			chunks: []string{"[ref]: https://example.com/docs\n\n", "See [the docs][ref] later.\n\n"},
		},
	}
	for _, tc := range crossBlockCases {
		t.Run(tc.name, func(t *testing.T) {
			key := "cross-" + tc.name
			var acc strings.Builder
			for i, chunk := range tc.chunks {
				acc.WriteString(chunk)
				got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				want := glamourNarrativeRowsWithThemeKey("blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey)
				if len(got) == 0 && len(want) == 0 {
					continue
				}
				assertRenderedRowsVisuallyEqual(t, width, got, want)
				_ = i
			}
		})
	}
}

func TestStreamingMarkdownIncrementalInvalidatesWidthThemeAndClipping(t *testing.T) {
	clearGlamourCache()
	mocha := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	latte := tuikit.ResolveSelectedTheme("catppuccin-latte", nil, false, false, colorprofile.TrueColor)
	key := "invalidate-width-theme-clip"

	p1 := "## First 标题\n\nParagraph one with **bold** and `inline`.\n\n"
	p2 := "```go\nfunc hello() { fmt.Println(\"world\") }\n```\n\n"
	_, _, _ = cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", p1, "· ", tuikit.LineStyleAssistant, 100, mocha, themeRenderCacheKey(mocha), nil)
	_, _, _ = cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", p1+p2, "· ", tuikit.LineStyleAssistant, 100, mocha, themeRenderCacheKey(mocha), nil)

	// Width change invalidates and matches fresh render at narrow width.
	gotNarrow, _, hit := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", p1+p2, "· ", tuikit.LineStyleAssistant, 52, mocha, themeRenderCacheKey(mocha), nil)
	if hit {
		t.Fatal("width change returned cached hit")
	}
	wantNarrow := glamourNarrativeRowsWithThemeKey("blk", p1+p2, "· ", tuikit.LineStyleAssistant, 52, mocha, themeRenderCacheKey(mocha))
	assertRenderedRowsVisuallyEqual(t, 52, gotNarrow, wantNarrow)

	// Theme change invalidates and matches fresh render in light theme.
	gotLatte, _, hit := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", p1+p2, "· ", tuikit.LineStyleAssistant, 52, latte, themeRenderCacheKey(latte), nil)
	if hit {
		t.Fatal("theme change returned cached hit")
	}
	wantLatte := glamourNarrativeRowsWithThemeKey("blk", p1+p2, "· ", tuikit.LineStyleAssistant, 52, latte, themeRenderCacheKey(latte))
	assertRenderedRowsVisuallyEqual(t, 52, gotLatte, wantLatte)

	// Clipping past activeNarrativeDisplayBytes (256 KiB) invalidates prefix cache cleanly.
	buf := &activeNarrativeBuffer{}
	ctx := BlockRenderContext{Width: 96, Theme: mocha, ThemeKey: themeRenderCacheKey(mocha)}
	blockUnit := "## Clipping Block\n\n" + strings.Repeat("streaming content line with words ", 20) + "\n\n"
	for len(buf.Text()) < activeNarrativeDisplayBytes-4096 {
		buf.Append(blockUnit)
	}
	_ = buf.RenderRowsAtWidth("clip-blk", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
	for range 20 {
		buf.Append(blockUnit)
	}
	gotClipped := buf.RenderRowsAtWidth("clip-blk", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
	if !strings.HasPrefix(buf.Text(), narrativeOmissionMarker) {
		t.Fatal("expected narrative buffer to clip past 256 KiB")
	}
	wantClipped := RenderTextWithContext(ctx, TextRenderRequest{
		Kind:            TextAssistant,
		Mode:            RenderStream,
		MarkdownPolicy:  MarkdownStableTail,
		Raw:             buf.Text(),
		Prefix:          "· ",
		Width:           ctx.Width,
		BlockID:         "clip-blk",
		StreamKey:       "fresh-clip-blk",
		LineStyle:       tuikit.LineStyleAssistant,
		StablePrefixRaw: buf.stablePrefixRaw,
		TailRaw:         buf.tailRaw,
	}).Rows
	assertRenderedRowsVisuallyEqual(t, ctx.Width, gotClipped, wantClipped)
	buf.Seal()
	gotSealed := buf.RenderRowsAtWidth("clip-blk", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
	wantSealed := glamourNarrativeRowsWithThemeKey("clip-blk", buf.Text(), "· ", tuikit.LineStyleAssistant, ctx.Width, mocha, ctx.ThemeKey)
	assertRenderedRowsVisuallyEqual(t, ctx.Width, gotSealed, wantSealed)
}

func TestMarkdownFenceUpdateCommonMarkBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		line        string
		inChar      byte
		inLen       int
		wantChar    byte
		wantLen     int
		wantToggled bool
	}{
		{"indented_4_spaces_not_open", "    ```go\n", 0, 0, 0, 0, false},
		{"tab_indented_not_open", "\t```go\n", 0, 0, 0, 0, false},
		{"indented_3_spaces_opens", "   ```go\n", 0, 0, '`', 3, true},
		{"inline_triple_backticks_not_open", "```inline```\n", 0, 0, 0, 0, false},
		{"backtick_info_with_backtick_not_open", "```go `meta`\n", 0, 0, 0, 0, false},
		{"tilde_info_with_backtick_opens", "~~~go `ok`\n", 0, 0, '~', 3, true},
		{"indented_4_spaces_not_close", "    ```\n", '`', 3, '`', 3, false},
		{"tab_indented_not_close", "\t```\n", '`', 3, '`', 3, false},
		{"shorter_fence_not_close", "```\n", '`', 4, '`', 4, false},
		{"trailing_text_not_close", "``` end\n", '`', 3, '`', 3, false},
		{"indented_3_spaces_closes", "   ````   \n", '`', 4, 0, 0, true},
		{"tilde_does_not_close_backtick", "~~~\n", '`', 3, '`', 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotChar, gotLen, gotToggled := markdownFenceUpdate(tc.line, tc.inChar, tc.inLen)
			if gotChar != tc.wantChar || gotLen != tc.wantLen || gotToggled != tc.wantToggled {
				t.Fatalf("markdownFenceUpdate(%q, %q, %d) = (%q, %d, %v), want (%q, %d, %v)",
					tc.line, tc.inChar, tc.inLen, gotChar, gotLen, gotToggled, tc.wantChar, tc.wantLen, tc.wantToggled)
			}
		})
	}
}

func TestStreamingMarkdownLinkRefDefinitionsInContainersAndMultiline(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	const width = 104

	cases := []struct {
		name   string
		chunks []string
	}{
		{
			name:   "blockquote_forward_ref",
			chunks: []string{"> [ref]: https://example.com/bq\n> quoted note\n\n", "See [the quote link][ref].\n\n"},
		},
		{
			name:   "blockquote_backward_ref",
			chunks: []string{"See [the quote link][ref].\n\n", "Middle paragraph.\n\n", "> [ref]: https://example.com/bq\n> quoted note\n\n"},
		},
		{
			name:   "list_backward_ref",
			chunks: []string{"See [list link][ref].\n\n", "- [ref]: https://example.com/list\n\n"},
		},
		{
			name:   "ordered_list_backward_ref",
			chunks: []string{"See [ordered link][ref].\n\n", "1. [ref]: https://example.com/olist\n\n"},
		},
		{
			name:   "nested_blockquote_list_backward_ref",
			chunks: []string{"See [nested link][ref].\n\n", "> - [ref]: https://example.com/nested\n\n"},
		},
		{
			name:   "multiline_label_forward_ref",
			chunks: []string{"Intro line.\n\n[multi\nline]: https://example.com/multi\n\n", "See [multi line].\n\n"},
		},
		{
			name:   "multiline_label_backward_ref",
			chunks: []string{"See [multi line].\n\n", "Middle paragraph.\n\n", "Footer line.\n\n[multi\nline]: https://example.com/multi\n\n"},
		},
		{
			name:   "blockquote_multiline_label_backward_ref",
			chunks: []string{"See [bq multi].\n\n", "> [bq\n> multi]: https://example.com/bqmulti\n> quoted note\n\n"},
		},
		{
			name:   "inline_triple_backticks_before_ref_and_list",
			chunks: []string{"See [after inline][ref].\n\n", "```inline```\n\n[ref]: https://example.com/inline\n\n"},
		},
		{
			name:   "indented_code_fence_before_ref",
			chunks: []string{"See [after indented][ref].\n\n", "    ```go\n    fmt.Println(1)\n\n[ref]: https://example.com/indented\n\n"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "refdef-" + tc.name
			var acc strings.Builder
			for _, chunk := range tc.chunks {
				acc.WriteString(chunk)
				got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				want := glamourNarrativeRowsWithThemeKey("blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey)
				if len(got) == 0 && len(want) == 0 {
					continue
				}
				assertRenderedRowsVisuallyEqual(t, width, got, want)
			}
		})
	}

	// Normal fenced or 4-space indented code blocks containing "]:" must NOT
	// falsely disable incremental prefix reuse.
	codeChunks := []string{
		"```go\n// [not-a-ref]: https://example.com/code\nfunc f() {}\n```\n\n",
		"    [indented-code]: https://example.com/indented\n\n",
		"Next ordinary paragraph after code.\n\n",
	}
	for i, chunk := range codeChunks {
		if containsMarkdownLinkRefDefinition(chunk) {
			t.Fatalf("chunk %d falsely detected link ref definition in code block: %q", i, chunk)
		}
	}
	key := "code-keeps-incremental"
	var acc strings.Builder
	for _, chunk := range codeChunks {
		acc.WriteString(chunk)
		got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
		want := glamourNarrativeRowsWithThemeKey("blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey)
		assertRenderedRowsVisuallyEqual(t, width, got, want)
	}
	glamourStreamingCache.Lock()
	entry := glamourStreamingCache.entries[key]
	glamourStreamingCache.Unlock()
	if entry.hasLinkRefDef {
		t.Fatal("code blocks with ']:' marked hasLinkRefDef=true and lost incremental optimization")
	}
}

func runProductionStreamingMarkdownPipeline(t *testing.T, chunks []string) (string, []string, string) {
	t.Helper()
	m := NewModel(Config{
		NoAnimation:  true,
		ColorProfile: colorprofile.TrueColor,
	})
	m.theme = tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	m.themeCacheKey = ""
	u, _ := m.Update(tea.WindowSizeMsg{Width: 104, Height: 80})
	m = u.(*Model)

	now := time.Now()
	for _, chunk := range chunks {
		u, _ = m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
			Kind:          TranscriptEventNarrative,
			NarrativeKind: TranscriptNarrativeAssistant,
			Scope:         ACPProjectionMain,
			ScopeID:       "prod-stream-parity",
			TurnID:        "prod-stream-turn",
			MessageID:     "prod-stream-msg",
			Actor:         "assistant",
			Text:          chunk,
			Final:         false,
		}}})
		m = u.(*Model)
		now = now.Add(time.Second)
		u, _ = m.Update(frameTickMsg{kind: frameTickRenderDrain, at: now})
		m = u.(*Model)
		for range 128 {
			if !m.hasImmediateStreamSmoothingWork() {
				break
			}
			now = now.Add(time.Second)
			u, _ = m.Update(frameTickMsg{kind: frameTickStreamSmoothing, at: now})
			m = u.(*Model)
		}
		if m.hasImmediateStreamSmoothingWork() {
			t.Fatal("stream smoothing did not drain via frameTickStreamSmoothing")
		}
		now = now.Add(time.Second)
		u, _ = m.Update(frameTickMsg{kind: frameTickViewportSync, at: now})
		m = u.(*Model)
		_ = m.View()
	}

	view := m.View().Content
	plain := append([]string(nil), m.viewportPlainLines...)
	block := requireMainACPTurnBlockForTest(t, m)
	stable := ""
	for _, ev := range block.Events {
		if ev.Kind == SEAssistant && ev.ActiveBuffer != nil {
			stable = ev.ActiveBuffer.stablePrefixRaw
		}
	}
	return view, plain, stable
}

func TestProductionStreamingMarkdownBatchedMatchesFullPrefixView(t *testing.T) {
	const longTail = "Trailing unpromoted raw tail text with enough ordinary words so that preceding Markdown blocks definitely cross the ninety-six rune stable promotion cutoff and exceed initial two-tail promotion threshold easily."
	const midTail = "Intermediate streaming suffix carrying enough ordinary characters and words so that the first batch exceeds two hundred runes and promotes the earlier blank-line boundary before the second batch arrives."

	cases := []struct {
		name               string
		batches            []string
		wantFirstPromoted  string
		forbidFirstPromote string
		wantPromotedSub    string
		wantPlainSub       []string
		forbidPlainSub     []string
		checkEveryPrefix   bool
	}{
		{
			name:            "html_spacing",
			batches:         []string{"<div>html</div>\n\n" + midTail, "\n\n" + longTail},
			wantPromotedSub: midTail,
		},
		{
			name:            "empty_fence_spacing",
			batches:         []string{"Intro.\n\n~~~\n~~~\n\n" + midTail, "\n\n" + longTail},
			wantPromotedSub: midTail,
		},
		{
			name:            "empty_heading_spacing",
			batches:         []string{"Intro.\n\n##\n\n" + midTail, "\n\n" + longTail},
			wantPromotedSub: midTail,
		},
		{
			name: "ordered_list_interrupting_paragraph",
			batches: []string{
				"Intro\n1. one\n\n1. **second** " + midTail,
				"\n\n" + longTail,
			},
			wantPromotedSub: "1. **second**",
			wantPlainSub:    []string{"1. one", "2. second"},
			forbidPlainSub:  []string{"1. second", "**second**"},
		},
		{
			name: "unordered_list_interrupting_paragraph_indented_continuation",
			batches: []string{
				"Intro\n- one\n\n  **second** " + midTail,
				"\n\n" + longTail,
			},
			wantPromotedSub: "**second**",
			wantPlainSub:    []string{"one", "second"},
			forbidPlainSub:  []string{"**second**"},
		},
		{
			name: "definition_list_indented_and_marker_continuation",
			batches: []string{
				"Term\n: one\n\n  **second** " + midTail,
				"\n\n: **third**\n\n" + longTail,
			},
			wantPromotedSub: ": **third**",
			wantPlainSub:    []string{"Term", "one", "second", "third"},
			forbidPlainSub:  []string{"**second**", "**third**"},
		},
		{
			name: "list_interrupting_paragraph_indented_link_ref_def",
			batches: []string{
				"See [docs][ref].\n1. one\n\n    [ref]: https://example.com/a\n    **second** " + midTail,
				"\n\n" + longTail,
			},
			wantPromotedSub: "**second**",
			wantPlainSub:    []string{"https://example.com/a", "second"},
			forbidPlainSub:  []string{"**second**", "[ref]:"},
		},
		{
			name: "fenced_code_4space_fake_close",
			batches: []string{
				"Intro paragraph.\n\n```text\nfirst line\n    ```\n\n**second** " + midTail,
				"\n\n```\n\nAfter code.\n\n" + longTail,
			},
			wantPromotedSub:  "After code.",
			wantPlainSub:     []string{"first line", "**second**", "After code."},
			checkEveryPrefix: true,
		},
		{
			name: "fenced_code_tab_fake_close",
			batches: []string{
				"Intro paragraph.\n\n```text\nfirst line\n\t```\n\n**second** " + midTail,
				"\n\n```\n\nAfter code.\n\n" + longTail,
			},
			wantPromotedSub:  "After code.",
			wantPlainSub:     []string{"first line", "**second**", "After code."},
			checkEveryPrefix: true,
		},
		{
			name: "fenced_code_invalid_backtick_info_and_true_close",
			batches: []string{
				"Intro paragraph.\n\n```go `invalid`\n\n**bold after invalid** " + midTail,
				"\n\n```text\ninside fence\n   ```   \n\n**bold after true close**\n\n" + longTail,
			},
			wantFirstPromoted: "```go `invalid`",
			wantPromotedSub:   "**bold after true close**",
			wantPlainSub:      []string{"bold after invalid", "inside fence", "bold after true close"},
			forbidPlainSub:    []string{"**bold after invalid**", "**bold after true close**"},
			checkEveryPrefix:  true,
		},
		{
			name: "cross_block_html_comment",
			batches: []string{
				"Intro paragraph.\n\n<!-- hidden start\n\nsecret middle line " + midTail,
				"\n\nhidden end -->\n\nVisible **after**.\n\n" + longTail,
			},
			forbidFirstPromote: "<!-- hidden start",
			wantPromotedSub:    "Visible **after**.",
			wantPlainSub:       []string{"Intro paragraph.", "Visible after."},
			forbidPlainSub:     []string{"secret middle line", "hidden end -->", "**after**"},
			checkEveryPrefix:   true,
		},
		{
			name: "indented_fenced_code_inside_list",
			batches: []string{
				"1. item one\n\n    ```text\n    code line one\n\n    **still code** " + midTail,
				"\n    ```\n\nAfter list.\n\n" + longTail,
			},
			wantPromotedSub:  "After list.",
			wantPlainSub:     []string{"code line one", "**still code**", "After list."},
			checkEveryPrefix: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearGlamourCache()
			if tc.checkEveryPrefix {
				for end := 1; end < len(tc.batches); end++ {
					prefixBatches := tc.batches[:end]
					clearGlamourCache()
					gotView, gotPlain, gotPrefixStable := runProductionStreamingMarkdownPipeline(t, prefixBatches)
					clearGlamourCache()
					wantView, wantPlain, _ := runProductionStreamingMarkdownPipeline(t, []string{strings.Join(prefixBatches, "")})
					if end == 1 && tc.wantFirstPromoted != "" && !strings.Contains(gotPrefixStable, tc.wantFirstPromoted) {
						t.Fatalf("first batch did not promote %q: stable=%q", tc.wantFirstPromoted, gotPrefixStable)
					}
					if end == 1 && tc.forbidFirstPromote != "" && strings.Contains(gotPrefixStable, tc.forbidFirstPromote) {
						t.Fatalf("first batch prematurely promoted %q: stable=%q", tc.forbidFirstPromote, gotPrefixStable)
					}
					if !slices.Equal(gotPlain, wantPlain) {
						t.Fatalf("intermediate prefix %d plain diverged:\n--- got ---\n%s\n--- want ---\n%s",
							end, strings.Join(gotPlain, "\n"), strings.Join(wantPlain, "\n"))
					}
					if gotView != wantView {
						t.Fatalf("intermediate prefix %d View() diverged:\n--- got ---\n%s\n--- want ---\n%s",
							end, ansi.Strip(gotView), ansi.Strip(wantView))
					}
				}
			}

			clearGlamourCache()
			gotView, gotPlain, gotStable := runProductionStreamingMarkdownPipeline(t, tc.batches)
			clearGlamourCache()
			wantView, wantPlain, wantStable := runProductionStreamingMarkdownPipeline(t, []string{strings.Join(tc.batches, "")})

			if !strings.Contains(gotStable, tc.wantPromotedSub) {
				t.Fatalf("expected %q to be promoted into stable prefix, got stable=%q", tc.wantPromotedSub, gotStable)
			}
			if gotStable != wantStable {
				t.Fatalf("stable prefix diverged:\n got=%q\nwant=%q", gotStable, wantStable)
			}
			if !slices.Equal(gotPlain, wantPlain) {
				t.Fatalf("batched plain lines diverged from full prefix:\n--- got ---\n%s\n--- want ---\n%s",
					strings.Join(gotPlain, "\n"), strings.Join(wantPlain, "\n"))
			}
			if gotView != wantView {
				t.Fatalf("batched View() diverged from full prefix:\n--- got ---\n%s\n--- want ---\n%s",
					ansi.Strip(gotView), ansi.Strip(wantView))
			}

			joinedPlain := strings.Join(gotPlain, "\n")
			for _, sub := range tc.wantPlainSub {
				if !strings.Contains(joinedPlain, sub) {
					t.Fatalf("rendered plain output missing %q:\n%s", sub, joinedPlain)
				}
			}
			for _, sub := range tc.forbidPlainSub {
				if strings.Contains(joinedPlain, sub) {
					t.Fatalf("rendered plain output unexpectedly contained %q:\n%s", sub, joinedPlain)
				}
			}
		})
	}
}

func TestStreamingMarkdownBoundariesCommonMarkFencesAndHTMLBlocks(t *testing.T) {
	collect := func(raw string) []int {
		var out []int
		for b := range streamingMarkdownBoundaries(raw) {
			out = append(out, b)
		}
		return out
	}

	// Literal tab and 4-space fences must not close an open fence; only a valid
	// <4-column fence closes it.
	raw := "Intro\n\n```text\nline1\n\t```\n\n**still code**\n    ```\n\n   ```   \n\nAfter.\n\n"
	boundaries := collect(raw)
	if len(boundaries) != 3 {
		t.Fatalf("boundaries = %v, want 3 (after Intro, after true close, after After)", boundaries)
	}
	if got := raw[:boundaries[0]]; got != "Intro\n\n" {
		t.Fatalf("boundary[0] prefix = %q, want %q", got, "Intro\n\n")
	}
	if got := raw[:boundaries[1]]; !strings.HasSuffix(got, "   ```   \n\n") {
		t.Fatalf("boundary[1] did not wait for true close: %q", got)
	}

	// Invalid backtick info string must not open a fence.
	invalidInfo := "```go `bad`\n\n**bold**\n\n"
	if got := collect(invalidInfo); len(got) != 2 {
		t.Fatalf("invalid backtick info suppressed boundaries: %v", got)
	}

	// Multi-line HTML comment and <pre> block must not yield internal blank-line boundaries.
	htmlComment := "Intro\n\n<!-- start\n\nhidden\n\nend -->\n\nAfter\n\n"
	htmlBoundaries := collect(htmlComment)
	if len(htmlBoundaries) != 3 || !strings.HasSuffix(htmlComment[:htmlBoundaries[1]], "end -->\n\n") {
		t.Fatalf("HTML comment boundaries = %v (prefix1=%q)", htmlBoundaries, htmlComment[:htmlBoundaries[min(1, len(htmlBoundaries)-1)]])
	}
	singleLineComment := "<!-- one line -->\n\nAfter\n\n"
	if got := collect(singleLineComment); len(got) != 2 {
		t.Fatalf("single-line HTML comment suppressed boundaries: %v", got)
	}
	preBlock := "<pre>\nline1\n\nline2\n</pre>\n\nAfter\n\n"
	if got := collect(preBlock); len(got) != 2 || !strings.HasSuffix(preBlock[:got[0]], "</pre>\n\n") {
		t.Fatalf("<pre> HTML block boundaries = %v", got)
	}
}

func TestStreamingMarkdownDirectCacheExtensionFallsBackOnInterruptingListsAndOpenBlocks(t *testing.T) {
	clearGlamourCache()
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	const width = 104

	cases := []struct {
		name   string
		chunks []string
	}{
		{
			name:   "ordered_list_interrupting_paragraph",
			chunks: []string{"Intro\n1. one\n\n", "1. **second**\n\n"},
		},
		{
			name:   "unordered_list_interrupting_paragraph_continuation",
			chunks: []string{"Intro\n- one\n\n", "  **second**\n\n"},
		},
		{
			name:   "definition_list_indented_continuation",
			chunks: []string{"Term\n: one\n\n", "  **second**\n\n", ": **third**\n\n"},
		},
		{
			name:   "list_interrupting_paragraph_indented_link_ref_def",
			chunks: []string{"See [docs][ref].\n1. one\n\n", "    [ref]: https://example.com/a\n    **second**\n\n"},
		},
		{
			name:   "unclosed_html_comment_prefix",
			chunks: []string{"Intro.\n\n<!-- open comment\n\n", "hidden\n\nend -->\n\nVisible.\n\n"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "direct-fallback-" + tc.name
			var acc strings.Builder
			for _, chunk := range tc.chunks {
				acc.WriteString(chunk)
				got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				want := glamourNarrativeRowsWithThemeKey("blk", acc.String(), "· ", tuikit.LineStyleAssistant, width, theme, themeKey)
				assertRenderedRowsVisuallyEqual(t, width, got, want)
			}
		})
	}
}

func TestProductionStreamingMarkdownLeadingSpaceParagraphsPromoteIncrementally(t *testing.T) {
	for _, indent := range []string{" ", "  ", "   "} {
		t.Run(fmt.Sprintf("indent_%d", len(indent)), func(t *testing.T) {
			const count = 128
			chunks := make([]string, 0, count)
			for i := range count {
				chunks = append(chunks, fmt.Sprintf("%s**Section %03d** ordinary body text describing streaming progress for paragraph %03d.\n\n", indent, i, i))
			}

			clearGlamourCache()
			gotView, gotPlain, gotStable := runProductionStreamingMarkdownPipeline(t, chunks)
			clearGlamourCache()
			wantView, wantPlain, wantStable := runProductionStreamingMarkdownPipeline(t, []string{strings.Join(chunks, "")})

			if len(gotStable) == 0 {
				t.Fatalf("leading-space paragraphs failed to promote any stable prefix (stable=0 bytes)")
			}
			if !strings.Contains(gotStable, "**Section 124**") {
				t.Fatalf("expected **Section 124** in stable prefix, len(stable)=%d", len(gotStable))
			}
			if gotStable != wantStable {
				t.Fatalf("stable prefix diverged: len(got)=%d len(want)=%d", len(gotStable), len(wantStable))
			}
			if !slices.Equal(gotPlain, wantPlain) {
				t.Fatalf("batched plain lines diverged from full prefix:\n--- got ---\n%s\n--- want ---\n%s",
					strings.Join(gotPlain, "\n"), strings.Join(wantPlain, "\n"))
			}
			if gotView != wantView {
				t.Fatalf("batched View() diverged from full prefix")
			}
			joined := strings.Join(gotPlain, "\n")
			if strings.Contains(joined, "**Section 124**") {
				t.Fatalf("promoted paragraph 124 still rendered raw Markdown source")
			}
			if !strings.Contains(joined, "Section 124") {
				t.Fatalf("promoted paragraph 124 missing formatted text")
			}
		})
	}

	// Verify incremental prefix extension is actually used (not bypassed by
	// full re-rendering) across leading-space ordinary paragraphs.
	clearGlamourCache()
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	key := "leading-space-incremental-reuse"
	var acc strings.Builder
	for i := range 8 {
		fmt.Fprintf(&acc, " **Section %03d** ordinary body text for incremental reuse.\n\n", i)
		got, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(key, "blk", acc.String(), "· ", tuikit.LineStyleAssistant, 104, theme, themeKey, nil)
		want := glamourNarrativeRowsWithThemeKey("blk", acc.String(), "· ", tuikit.LineStyleAssistant, 104, theme, themeKey)
		assertRenderedRowsVisuallyEqual(t, 104, got, want)
	}
	glamourStreamingCache.Lock()
	entry := glamourStreamingCache.entries[key]
	glamourStreamingCache.Unlock()
	if entry.endsWithList || entry.trailingBlankRows != 0 || entry.endsWithDefList || entry.endsWithIndentedCode || entry.endsWithUnclosedBlock {
		t.Fatalf("leading-space ordinary paragraphs set conservative fallback flags: %#v", entry.streamingMarkdownMeta)
	}

	// Verify simple tight lists keep incremental reuse when followed by an
	// ordinary paragraph without adding any extra spacing.
	tightKey := "tight-list-keeps-incremental"
	_, _, _ = cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(tightKey, "blk", "- one\n- two\n\n", "· ", tuikit.LineStyleAssistant, 104, theme, themeKey, nil)
	glamourStreamingCache.Lock()
	tightEntry := glamourStreamingCache.entries[tightKey]
	glamourStreamingCache.Unlock()
	if !tightEntry.endsWithList || tightEntry.trailingBlankRows != 0 {
		t.Fatalf("simple tight list meta = %#v, want endsWithList=true trailingBlankRows=0", tightEntry.streamingMarkdownMeta)
	}
}

func TestProductionStreamingMarkdownComplexListContainersMatchFullPrefixView(t *testing.T) {
	const longTail = "Trailing unpromoted raw tail text with enough ordinary words so that preceding Markdown blocks definitely cross the ninety-six rune stable promotion cutoff and exceed initial two-tail promotion threshold easily."
	const midTail = "Ordinary paragraph following the complex container with enough ordinary characters and words so that batch one exceeds two hundred runes and promotes the container prefix cleanly before batch two arrives."

	cases := []struct {
		name            string
		batches         []string
		wantFirstStable string
		wantSecondSub   string
	}{
		{
			name: "list_with_blockquote_then_paragraph",
			batches: []string{
				"- one\n\n  > quote\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "> quote",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_table_then_paragraph",
			batches: []string{
				"- one\n\n  | Col1 | Col2 |\n  |---|---|\n  | a | b |\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "| a | b |",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_indented_code_then_paragraph",
			batches: []string{
				"- one\n\n      indented_code()\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "indented_code()",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_heading_then_paragraph",
			batches: []string{
				"- one\n\n  ## Nested Heading\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "## Nested Heading",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_4space_fenced_code_then_paragraph",
			batches: []string{
				"1. one\n\n    ```text\n    fenced inside ordered list\n    ```\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "fenced inside ordered list",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_2space_fenced_code_then_paragraph",
			batches: []string{
				"- one\n\n  ```text\n  fenced inside bullet\n  ```\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "fenced inside bullet",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "list_with_loose_paragraph_then_paragraph",
			batches: []string{
				"- one\n\n  second paragraph in item\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "second paragraph in item",
			wantSecondSub:   "Second ordinary paragraph.",
		},
		{
			name: "blockquote_with_nested_blocks_then_paragraph",
			batches: []string{
				"> - one\n>\n> ```go\n> x := 1\n> ```\n\n" + midTail,
				"\n\nSecond ordinary paragraph.\n\n" + longTail,
			},
			wantFirstStable: "x := 1",
			wantSecondSub:   "Second ordinary paragraph.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearGlamourCache()
			_, _, firstStable := runProductionStreamingMarkdownPipeline(t, tc.batches[:1])
			if !strings.Contains(firstStable, tc.wantFirstStable) {
				t.Fatalf("batch 1 did not promote %q into stable prefix: stable=%q", tc.wantFirstStable, firstStable)
			}

			clearGlamourCache()
			gotView, gotPlain, gotStable := runProductionStreamingMarkdownPipeline(t, tc.batches)
			clearGlamourCache()
			wantView, wantPlain, wantStable := runProductionStreamingMarkdownPipeline(t, []string{strings.Join(tc.batches, "")})

			if !strings.Contains(gotStable, tc.wantSecondSub) {
				t.Fatalf("batch 2 did not promote %q into stable prefix: stable=%q", tc.wantSecondSub, gotStable)
			}
			if gotStable != wantStable {
				t.Fatalf("stable prefix diverged:\n got=%q\nwant=%q", gotStable, wantStable)
			}
			if !slices.Equal(gotPlain, wantPlain) {
				t.Fatalf("batched plain lines diverged from full prefix:\n--- got ---\n%s\n--- want ---\n%s",
					strings.Join(gotPlain, "\n"), strings.Join(wantPlain, "\n"))
			}
			if gotView != wantView {
				t.Fatalf("batched View() diverged from full prefix:\n--- got ---\n%s\n--- want ---\n%s",
					ansi.Strip(gotView), ansi.Strip(wantView))
			}
		})
	}
}

func TestStreamingMarkdownAlternatingComplexListsReusePrefix(t *testing.T) {
	const width = 72
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	for _, tc := range []struct{ name, nested string }{
		{"quote", "  > quote"},
		{"fence", "  ~~~text\n  code\n  ~~~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGlamourCache()
			const prefix = "· "
			raw := "Earlier **stable** paragraph.\n\n"
			render := func() []RenderedRow {
				rows, _, _ := cachedStreamingNarrativePrefixRowsForKeyWithThemeKey(t.Name(), "blk", raw, prefix, tuikit.LineStyleAssistant, width, theme, themeKey, nil)
				return rows
			}
			render()
			for i := range 6 {
				for _, chunk := range []string{fmt.Sprintf("- item %d\n\n%s\n\n", i, tc.nested), fmt.Sprintf("Outside paragraph %d.\n\n", i)} {
					raw += chunk
					got := render()
					// Inspect the actual render input before the full-render oracle
					// populates its own cache entry for this prefix.
					wrapWidth := width - graphemeWidth(prefix)
					if _, full := defaultGlamourOutputCache.lookup(raw, wrapWidth, themeKey, tuikit.LineStyleAssistant); full {
						t.Fatalf("rendered all %d bytes after appending %q", len(raw), chunk)
					}
					if _, delta := defaultGlamourOutputCache.lookup(chunk, wrapWidth, themeKey, tuikit.LineStyleAssistant); !delta {
						t.Fatalf("missing incremental render for %q", chunk)
					}
					want := glamourNarrativeRowsWithThemeKey("blk", raw, prefix, tuikit.LineStyleAssistant, width, theme, themeKey)
					assertRenderedRowsVisuallyEqual(t, width, got, want)
				}
			}
		})
	}
}
