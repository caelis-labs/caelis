package tuiapp

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

var perfRegressionFrameSink string

func newPerfHistoryModel(tb testing.TB, turns int, themeName string, historical bool, noAnimation bool) *Model {
	tb.Helper()
	tb.Setenv("CAELIS_THEME", themeName)
	m := NewModel(Config{
		NoAnimation:  noAnimation,
		ColorProfile: colorprofile.TrueColor,
	})
	m.Update(tea.WindowSizeMsg{Width: 180, Height: 60})
	m.resetConversationView()
	for turn := range turns {
		id := fmt.Sprintf("perf-turn-%04d", turn)
		m.doc.Append(NewUserNarrativeBlock(fmt.Sprintf("排查任务 %d：检查构建与渲染性能", turn)))
		block := NewMainACPTurnBlock(id)
		block.Historical = historical
		block.Status = "completed"
		var body strings.Builder
		fmt.Fprintf(&body, "## 阶段结论 %d\n\n- 使用 `go test ./surfaces/tui/app` 验证第 %d 轮\n- 含中文说明与英文 tokens\n\n```go\nfunc check%d() int { return %d }\n```\n", turn, turn, turn, turn)
		block.ReplaceFinalStreamEvent(SEAssistant, body.String(), narrativeSourceIdentity{})
		for toolIdx := range 4 {
			callID := fmt.Sprintf("call-%04d-%d", turn, toolIdx)
			block.UpdateToolWithMeta(
				callID,
				surfaceToolRunCommand,
				fmt.Sprintf("go test -run Test%d_%d ./surfaces/tui/app", turn, toolIdx),
				fmt.Sprintf("ok  \tpkg/case_%d_%d\t0.12s\nPASS\n", turn, toolIdx),
				true,
				false,
				ToolUpdateMeta{Terminal: true, OutputTerminal: true},
			)
		}
		m.doc.Append(block)
	}
	m.markViewportStructureDirty()
	m.syncViewportContent()
	m.viewport.GotoBottom()
	m.refreshViewportFollowStateFromOffset()
	_ = m.View()
	return m
}

func appendPerfRunningToolTurn(m *Model, turnID, callID string) *MainACPTurnBlock {
	block := NewMainACPTurnBlock(turnID)
	block.Status = "running"
	block.UpdateToolWithMeta(
		callID,
		surfaceToolRunCommand,
		"go test -v ./...",
		"running suite...\n",
		false,
		false,
		ToolUpdateMeta{Terminal: true, OutputTerminal: true},
	)
	m.doc.Append(block)
	m.mainTimelineTailID = block.BlockID()
	m.liveTurn.Active = true
	m.markViewportStructureDirty()
	m.syncViewportContent()
	_ = m.View()
	return block
}

func perfStreamingMarkdownChunks(paragraphs int) []string {
	var full strings.Builder
	for i := range paragraphs {
		fmt.Fprintf(&full, "## Section %03d 进展\n\n这是第 %03d 段流式输出，包含 **重点说明**、`go test ./surfaces/tui/app` 与 [文档](https://example.com/%03d)。\n\n```go\nfunc step%03d(n int) int {\n\treturn n + %d\n}\n```\n\n", i, i, i, i, i)
	}
	raw := full.String()
	const chunkBytes = 48
	chunks := make([]string, 0, (len(raw)+chunkBytes-1)/chunkBytes)
	for offset := 0; offset < len(raw); offset += chunkBytes {
		chunks = append(chunks, raw[offset:min(len(raw), offset+chunkBytes)])
	}
	return chunks
}

func TestSpinnerPulseRunningToolUsesIncrementalSync(t *testing.T) {
	m := newPerfHistoryModel(t, 64, "auto", true, false)
	appendPerfRunningToolTurn(m, "active-pulse", "call-active-pulse")
	fullBefore := m.diag.ViewportFullSyncs
	incBefore := m.diag.ViewportIncrementalSyncs
	for range len(runningSpinnerFrames) {
		updated, _ := m.Update(spinner.TickMsg{ID: m.spinner.ID(), Time: time.Now()})
		m = updated.(*Model)
		_ = m.View()
	}
	if fullDelta := m.diag.ViewportFullSyncs - fullBefore; fullDelta != 0 {
		t.Fatalf("spinner pulse triggered %d full viewport syncs, want 0 (incremental=%d)", fullDelta, m.diag.ViewportIncrementalSyncs-incBefore)
	}
	if incDelta := m.diag.ViewportIncrementalSyncs - incBefore; incDelta == 0 {
		t.Fatal("spinner pulse did not incrementally sync the active running block")
	}
}

func TestSpinnerPulseOffscreenRunningToolSkipsViewportSync(t *testing.T) {
	m := newPerfHistoryModel(t, 64, "auto", true, false)
	appendPerfRunningToolTurn(m, "active-pulse-offscreen", "call-active-pulse-offscreen")
	m.viewport.SetYOffset(0)
	m.refreshViewportFollowStateFromOffset()
	fullBefore := m.diag.ViewportFullSyncs
	incBefore := m.diag.ViewportIncrementalSyncs
	blockBefore := m.diag.BlockRenderCallsByKind[BlockMainACPTurn]
	for range len(runningSpinnerFrames) {
		updated, _ := m.Update(spinner.TickMsg{ID: m.spinner.ID(), Time: time.Now()})
		m = updated.(*Model)
		_ = m.View()
	}
	if fullDelta := m.diag.ViewportFullSyncs - fullBefore; fullDelta != 0 {
		t.Fatalf("offscreen spinner pulse triggered %d full viewport syncs, want 0", fullDelta)
	}
	if incDelta := m.diag.ViewportIncrementalSyncs - incBefore; incDelta != 0 {
		t.Fatalf("offscreen spinner pulse triggered %d incremental syncs, want 0", incDelta)
	}
	if blockDelta := m.diag.BlockRenderCallsByKind[BlockMainACPTurn] - blockBefore; blockDelta != 0 {
		t.Fatalf("offscreen spinner pulse rendered %d blocks, want 0", blockDelta)
	}
}

func BenchmarkSpinnerPulseRunningTool(b *testing.B) {
	for _, themeName := range []string{"auto", "catppuccin-mocha"} {
		for _, turns := range []int{16, 64, 256, 512} {
			b.Run(fmt.Sprintf("theme=%s/turns=%d", themeName, turns), func(b *testing.B) {
				m := newPerfHistoryModel(b, turns, themeName, true, false)
				appendPerfRunningToolTurn(m, "active-pulse", "call-active-pulse")
				fullBefore := m.diag.ViewportFullSyncs
				setBefore := m.diag.ViewportSetContentLines
				blockBefore := m.diag.BlockRenderCallsByKind[BlockMainACPTurn]
				b.ReportAllocs()
				for b.Loop() {
					for range len(runningSpinnerFrames) {
						updated, _ := m.Update(spinner.TickMsg{ID: m.spinner.ID(), Time: time.Now()})
						m = updated.(*Model)
						perfRegressionFrameSink = m.View().Content
					}
				}
				n := float64(max(1, b.N))
				b.ReportMetric(float64(m.diag.ViewportFullSyncs-fullBefore)/n, "fullSync/10ticks")
				b.ReportMetric(float64(m.diag.ViewportSetContentLines-setBefore)/n, "setContent/10ticks")
				b.ReportMetric(float64(m.diag.BlockRenderCallsByKind[BlockMainACPTurn]-blockBefore)/n, "blockRender/10ticks")
				b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
			})
		}
	}
}

func BenchmarkStreamingMarkdownPrefixGrowth(b *testing.B) {
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	for _, paragraphs := range []int{8, 24, 64, 128} {
		chunks := perfStreamingMarkdownChunks(paragraphs)
		b.Run(fmt.Sprintf("paragraphs=%d", paragraphs), func(b *testing.B) {
			var glamourTotal int
			ctx := BlockRenderContext{
				Width:                104,
				Theme:                theme,
				ThemeKey:             themeKey,
				ObserveGlamourRender: func() { glamourTotal++ },
			}
			b.ReportAllocs()
			for b.Loop() {
				clearGlamourCache()
				buf := &activeNarrativeBuffer{}
				var last []RenderedRow
				for _, chunk := range chunks {
					buf.Append(chunk)
					last = buf.RenderRowsAtWidth("stream-growth", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
				}
				if len(last) > 0 {
					perfRegressionFrameSink = last[len(last)-1].Styled
				}
			}
			b.ReportMetric(float64(len(chunks)), "chunks")
			b.ReportMetric(float64(glamourTotal)/float64(max(1, b.N)), "glamour/op")
		})
	}
}

func BenchmarkStreamingMarkdownLeadingSpaceParagraphs(b *testing.B) {
	theme := tuikit.ResolveSelectedTheme("catppuccin-mocha", nil, true, false, colorprofile.TrueColor)
	themeKey := themeRenderCacheKey(theme)
	for _, paragraphs := range []int{128, 256} {
		chunks := make([]string, 0, paragraphs)
		for i := range paragraphs {
			chunks = append(chunks, fmt.Sprintf(" **Section %03d** ordinary body text describing streaming progress for paragraph %03d.\n\n", i, i))
		}
		b.Run(fmt.Sprintf("paragraphs=%d", paragraphs), func(b *testing.B) {
			var glamourTotal int
			var lastStableBytes int
			ctx := BlockRenderContext{
				Width:                104,
				Theme:                theme,
				ThemeKey:             themeKey,
				ObserveGlamourRender: func() { glamourTotal++ },
			}
			b.ReportAllocs()
			for b.Loop() {
				clearGlamourCache()
				buf := &activeNarrativeBuffer{}
				var last []RenderedRow
				for _, chunk := range chunks {
					buf.Append(chunk)
					last = buf.RenderRowsAtWidth("stream-leading-space", "· ", tuikit.LineStyleAssistant, ctx.Width, ctx)
				}
				lastStableBytes = len(buf.stablePrefixRaw)
				if len(last) > 0 {
					perfRegressionFrameSink = last[len(last)-1].Styled
				}
			}
			b.ReportMetric(float64(lastStableBytes), "stableBytes")
			b.ReportMetric(float64(glamourTotal)/float64(max(1, b.N)), "glamour/op")
		})
	}
}

func BenchmarkNamedThemeTypingFrame(b *testing.B) {
	for _, themeName := range []string{"auto", "catppuccin-mocha"} {
		for _, turns := range []int{16, 256, 512} {
			b.Run(fmt.Sprintf("theme=%s/turns=%d", themeName, turns), func(b *testing.B) {
				m := newPerfHistoryModel(b, turns, themeName, true, true)
				var updTotal, viewTotal time.Duration
				b.ReportAllocs()
				for index := 0; b.Loop(); index++ {
					var msg tea.KeyPressMsg
					if index&1 == 1 {
						msg = tea.KeyPressMsg{Code: tea.KeyBackspace}
					} else {
						r := rune('a' + ((index / 2) % 26))
						msg = tea.KeyPressMsg{Code: r, Text: string(r)}
					}
					start := time.Now()
					updated, _ := m.Update(msg)
					updTotal += time.Since(start)
					m = updated.(*Model)
					vStart := time.Now()
					perfRegressionFrameSink = m.View().Content
					viewTotal += time.Since(vStart)
				}
				n := float64(max(1, b.N))
				b.ReportMetric(float64(updTotal.Microseconds())/n, "upd-us")
				b.ReportMetric(float64(viewTotal.Microseconds())/n, "view-us")
			})
		}
	}
}

func BenchmarkHighFreqToolOutputFrame(b *testing.B) {
	for _, mode := range []string{"append_exact", "preview_replace"} {
		for _, turns := range []int{16, 64, 256, 512, 2048, 8192} {
			b.Run(fmt.Sprintf("mode=%s/turns=%d", mode, turns), func(b *testing.B) {
				m := newPerfHistoryModel(b, turns, "auto", true, true)
				appendPerfRunningToolTurn(m, "active-tool-turn", "call-active-tool")
				setBefore := m.diag.ViewportSetContentLines
				fullBefore := m.diag.ViewportFullSyncs
				b.ReportAllocs()
				for index := 0; b.Loop(); index++ {
					var out string
					ev := TranscriptEvent{
						Kind:               TranscriptEventTool,
						Scope:              ACPProjectionMain,
						TurnID:             "active-tool-turn",
						ToolCallID:         "call-active-tool",
						ToolName:           surfaceToolRunCommand,
						ToolArgs:           "go test -v ./...",
						ToolTerminal:       true,
						ToolOutputTerminal: true,
					}
					if mode == "append_exact" {
						out = fmt.Sprintf("step %05d: compiled package surfaces/tui/app ok\n", index)
						ev.ToolOutputExact = true
					} else {
						out = fmt.Sprintf("line %05d a\nline %05d b\nline %05d c\nline %05d d\nline %05d e", index, index, index, index, index)
						ev.ToolOutputReplacement = true
					}
					ev.ToolOutput = out
					updated, _ := m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{ev}})
					m = updated.(*Model)
					m.Update(frameTickMsg{kind: frameTickRenderDrain, at: time.Now()})
					m.Update(frameTickMsg{kind: frameTickViewportSync, at: time.Now()})
					perfRegressionFrameSink = m.View().Content
				}
				n := float64(max(1, b.N))
				b.ReportMetric(float64(m.diag.ViewportSetContentLines-setBefore)/n, "setContent/op")
				b.ReportMetric(float64(m.diag.ViewportFullSyncs-fullBefore)/n, "fullSync/op")
				b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
			})
		}
	}
}

func BenchmarkHistoryScrollCrossBlock(b *testing.B) {
	for _, mode := range []string{"restored_pgup", "live_pgup"} {
		historical := mode == "restored_pgup"
		for _, turns := range []int{16, 64, 256, 512} {
			b.Run(fmt.Sprintf("mode=%s/turns=%d", mode, turns), func(b *testing.B) {
				m := newPerfHistoryModel(b, turns, "auto", historical, true)
				setBefore := m.diag.ViewportSetContentLines
				blockBefore := m.diag.BlockRenderCallsByKind[BlockMainACPTurn]
				b.ReportAllocs()
				for b.Loop() {
					if m.viewportVisibleOffset() < m.viewport.Height()*2 {
						m.setViewportFollowState(viewportFollowTail)
						m.viewport.GotoBottom()
						m.materializeVisibleViewport()
					}
					updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
					m = updated.(*Model)
					perfRegressionFrameSink = m.View().Content
				}
				n := float64(max(1, b.N))
				b.ReportMetric(float64(m.diag.ViewportSetContentLines-setBefore)/n, "setContent/op")
				b.ReportMetric(float64(m.diag.BlockRenderCallsByKind[BlockMainACPTurn]-blockBefore)/n, "blockRender/op")
				b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
			})
		}
	}
}

func TestHighFreqToolOutputAndScrollAvoidFullHistorySetContent(t *testing.T) {
	m := newPerfHistoryModel(t, 256, "auto", true, true)
	appendPerfRunningToolTurn(m, "active-tool-check", "call-active-tool-check")
	setBefore := m.diag.ViewportSetContentLines
	for i := range 20 {
		updated, _ := m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
			Kind:               TranscriptEventTool,
			Scope:              ACPProjectionMain,
			TurnID:             "active-tool-check",
			ToolCallID:         "call-active-tool-check",
			ToolName:           surfaceToolRunCommand,
			ToolArgs:           "go test -v ./...",
			ToolOutput:         fmt.Sprintf("line %03d ok\n", i),
			ToolTerminal:       true,
			ToolOutputTerminal: true,
			ToolOutputExact:    true,
		}}})
		m = updated.(*Model)
		m.Update(frameTickMsg{kind: frameTickRenderDrain, at: time.Now()})
		m.Update(frameTickMsg{kind: frameTickViewportSync, at: time.Now()})
		frame := m.View().Content
		if !strings.Contains(frame, fmt.Sprintf("line %03d ok", i)) {
			t.Fatalf("live tool output line %03d missing from visible frame", i)
		}
	}
	if setDelta := m.diag.ViewportSetContentLines - setBefore; setDelta != 0 {
		t.Fatalf("20 follow-tail tool updates called SetContentLines %d times, want 0", setDelta)
	}

	// Scrolling up must still reveal history, keep anchor stable, and avoid
	// copying full-history ANSI bytes into Bubbles viewport.
	bytesBefore := m.diag.ViewportSetContentBytes
	for range 8 {
		updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
		m = updated.(*Model)
		_ = m.View()
		assertVisibleViewportMaterialized(t, m)
	}
	if m.isViewportFollowTail() {
		t.Fatal("PgUp stayed in follow-tail mode")
	}
	if byteDelta := m.diag.ViewportSetContentBytes - bytesBefore; byteDelta != 0 {
		t.Fatalf("cross-block PgUp copied %d styled bytes into Bubbles viewport, want 0", byteDelta)
	}

	// End key must return cleanly to the live tail and keep the running output visible.
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = updated.(*Model)
	if !m.isViewportFollowTail() || m.viewportVisibleOffset() != m.viewportMaxOffset() {
		t.Fatalf("End failed to return to tail: follow=%v offset=%d max=%d", m.isViewportFollowTail(), m.viewportVisibleOffset(), m.viewportMaxOffset())
	}
	if !strings.Contains(m.View().Content, "line 019 ok") {
		t.Fatal("End lost live tool output at tail")
	}
}

func TestViewportLiveToolAcrossResizeAndThemeChange(t *testing.T) {
	m := newPerfHistoryModel(t, 64, "auto", true, true)
	block := appendPerfRunningToolTurn(m, "resize", "cmd")
	for i := range 48 {
		line := fmt.Sprintf("进度 %03d", i)
		m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
			Kind: TranscriptEventTool, Scope: ACPProjectionMain, TurnID: "resize",
			ToolCallID: "cmd", ToolName: surfaceToolRunCommand, ToolArgs: "go test -v ./...",
			ToolTerminal: true, ToolOutputTerminal: true, ToolOutputExact: true, ToolOutput: line + "\n",
		}}})
		m.Update(frameTickMsg{kind: frameTickRenderDrain, at: time.Now()})
		m.Update(frameTickMsg{kind: frameTickViewportSync, at: time.Now()})
		switch i % 12 {
		case 6:
			m.Update(tea.WindowSizeMsg{Width: 88, Height: 30})
			m.applySavedTheme("catppuccin-mocha")
		case 0:
			m.Update(tea.WindowSizeMsg{Width: 180, Height: 60})
			m.applySavedTheme("auto")
		}
		if !m.isViewportFollowTail() || m.viewportVisibleOffset() != m.viewportMaxOffset() ||
			!strings.Contains(ansi.Strip(m.View().Content), line) || m.doc.Find(block.BlockID()) != block {
			t.Fatalf("live tool lost its tail at update %d", i)
		}
		assertVisibleViewportMaterialized(t, m)
	}
}

func TestSustainedLiveSessionReclaimsOffscreenRebuildableCaches(t *testing.T) {
	m := NewModel(Config{NoAnimation: true, ColorProfile: colorprofile.TrueColor})
	m.Update(tea.WindowSizeMsg{Width: 180, Height: 60})
	m.resetConversationView()

	const totalTurns = 200
	for turn := range totalTurns {
		id := fmt.Sprintf("live-turn-%04d", turn)
		m.doc.Append(NewUserNarrativeBlock(fmt.Sprintf("第 %d 轮实时交互请求", turn)))
		block := NewMainACPTurnBlock(id)
		block.Status = "completed"
		var body strings.Builder
		fmt.Fprintf(&body, "## 实时结论 %d\n\n- 检查 `surfaces/tui/app` 第 %d 轮结果\n\n```go\nfunc live%d() int { return %d }\n```\n", turn, turn, turn, turn)
		block.ReplaceFinalStreamEvent(SEAssistant, body.String(), narrativeSourceIdentity{})
		for toolIdx := range 2 {
			callID := fmt.Sprintf("live-call-%04d-%d", turn, toolIdx)
			block.UpdateToolWithMeta(
				callID,
				surfaceToolRunCommand,
				fmt.Sprintf("echo live-%d-%d", turn, toolIdx),
				fmt.Sprintf("live output %d-%d\n", turn, toolIdx),
				true,
				false,
				ToolUpdateMeta{Terminal: true, OutputTerminal: true},
			)
		}
		m.doc.Append(block)
		m.markViewportStructureDirty()
		m.syncViewportContent()
		_ = m.View()
	}

	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	var retainedToolCaches, retainedNarrativeCaches, materializedBlocks, totalBlocks int
	for i, raw := range m.doc.Blocks() {
		b, ok := raw.(*MainACPTurnBlock)
		if !ok {
			continue
		}
		totalBlocks++
		if idx := m.viewportRenderEntryIndex(b.BlockID()); idx >= 0 && m.viewportRenderEntries[idx].materialized {
			materializedBlocks++
		}
		retainedToolCaches += len(b.toolPanelRenderCache)
		for _, ev := range b.Events {
			if ev.ActiveBuffer != nil && len(ev.ActiveBuffer.cachedRows) > 0 {
				retainedNarrativeCaches++
			}
		}
		_ = i
	}
	t.Logf("turns=%d blocks=%d materialized=%d retainedToolCaches=%d retainedNarrativeCaches=%d heapMB=%.2f",
		totalTurns, totalBlocks, materializedBlocks, retainedToolCaches, retainedNarrativeCaches, float64(stats.HeapAlloc)/(1024*1024))

	if totalBlocks != totalTurns {
		t.Fatalf("live history blocks = %d, want %d (must never delete history)", totalBlocks, totalTurns)
	}
	if retainedToolCaches > materializedBlocks*2+4 {
		t.Fatalf("offscreen toolPanelRenderCache not reclaimed: retained=%d materializedBlocks=%d", retainedToolCaches, materializedBlocks)
	}
	if retainedNarrativeCaches > materializedBlocks+4 {
		t.Fatalf("offscreen ActiveBuffer.cachedRows not reclaimed: retained=%d materializedBlocks=%d", retainedNarrativeCaches, materializedBlocks)
	}

	// Scrolling all the way back to Turn 0 must rebuild its full narrative and
	// tool output cleanly (no history lost) and support selection copy.
	m.viewport.SetYOffset(0)
	m.refreshViewportFollowStateFromOffset()
	topPlain := ansi.Strip(m.View().Content)
	assertVisibleViewportMaterialized(t, m)
	if !strings.Contains(topPlain, "第 0 轮实时交互请求") || !strings.Contains(topPlain, "实时结论 0") || !strings.Contains(topPlain, "live output 0-0") {
		t.Fatalf("scrolling back to turn 0 lost rebuilt history content:\n%s", topPlain)
	}
	m.selectionStart = textSelectionPoint{line: 0, col: 0}
	m.selectionEnd = textSelectionPoint{line: 6, col: 40}
	if sel := m.selectionText(); !strings.Contains(sel, "第 0 轮实时交互请求") {
		t.Fatalf("selection copy on rebuilt historical block failed: %q", sel)
	}
}
