package tuiapp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

func newMainTranscriptPerformanceModel(tb testing.TB, sections int, followTail bool) (*Model, *MainACPTurnBlock) {
	tb.Helper()
	m := NewModel(Config{NoAnimation: true, ColorProfile: colorprofile.TrueColor})
	m.theme = tuikit.ResolveThemeWithState(true, false, colorprofile.TrueColor)
	m.themeCacheKey = ""
	m.Update(tea.WindowSizeMsg{Width: 180, Height: 60})
	m.liveTurn.Active = true
	var history strings.Builder
	for section := range sections {
		fmt.Fprintf(&history, "## 结论 %d 👩‍💻\n\n- 使用 `go test` 验证\n- [链接](https://example.com/%d) 与 **加粗中文**\n\n", section, section)
	}
	m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
		Kind: TranscriptEventNarrative, Scope: ACPProjectionMain,
		TurnID: "long-turn", MessageID: "history", NarrativeKind: TranscriptNarrativeAssistant,
		Text: history.String(), Final: true,
	}}})
	appendMainTranscriptPerformanceDelta(m, "live output")
	_ = m.View()
	if !followTail {
		m.viewport.SetYOffset(m.viewportMaxOffset() / 2)
		m.refreshViewportFollowStateFromOffset()
	}
	_ = m.View()
	block, ok := m.doc.Find(m.mainTimelineTailID).(*MainACPTurnBlock)
	if !ok || len(m.viewportStyledLines) < sections {
		tb.Fatalf("long Turn fixture missing: rows=%d block=%T", len(m.viewportStyledLines), block)
	}
	if !mainACPBlockContainsText(block, fmt.Sprintf("## 结论 %d", sections-1)) {
		tb.Fatal("historical Markdown is outside the active block")
	}
	return m, block
}

func appendMainTranscriptPerformanceDelta(m *Model, text string) {
	m.Update(TranscriptEventsMsg{Events: []TranscriptEvent{{
		Kind: TranscriptEventNarrative, Scope: ACPProjectionMain,
		TurnID: "long-turn", MessageID: "live-message", NarrativeKind: TranscriptNarrativeAssistant,
		Text: text,
	}}})
	m.Update(frameTickMsg{kind: frameTickRenderDrain, at: time.Now()})
	// Deliver pending text and the viewport tick explicitly, excluding timer
	// waiting while retaining the production reducer and rendering work.
	m.flushAllPendingStreamSmoothingWithReason("performance")
	m.Update(frameTickMsg{kind: frameTickViewportSync, at: time.Now()})
}

func mainTranscriptPerformanceWheel(m *Model, index int) {
	button := tea.MouseWheelDown
	if index&1 == 0 {
		button = tea.MouseWheelUp
	}
	m.Update(tea.MouseWheelMsg(tea.Mouse{X: m.mainColumnX() + tuikit.GutterNarrative + 2, Y: 1, Button: button}))
}

func TestMainTranscriptLongTurnStreamReachesActiveBlock(t *testing.T) {
	m, block := newMainTranscriptPerformanceModel(t, 90, true)
	before := m.diag.BlockRenderCallsByKind[BlockMainACPTurn]
	for range 5 {
		appendMainTranscriptPerformanceDelta(m, "追加 ")
		_ = m.View()
	}
	if !mainACPBlockContainsText(block, strings.Repeat("追加 ", 5)) {
		t.Fatal("streaming deltas did not reach the existing long Turn")
	}
	if got := m.diag.BlockRenderCallsByKind[BlockMainACPTurn] - before; got != 5 {
		t.Fatalf("5 deltas rendered %d blocks, want 5", got)
	}
}

func BenchmarkMainTranscriptStreamFrame(b *testing.B) {
	for _, sections := range []int{20, 90, 360} {
		for _, followTail := range []bool{false, true} {
			b.Run(fmt.Sprintf("sections=%d/follow=%t", sections, followTail), func(b *testing.B) {
				m, block := newMainTranscriptPerformanceModel(b, sections, followTail)
				glamour := m.diag.GlamourRenderCalls
				b.ReportAllocs()
				for index := 0; b.Loop(); index++ {
					appendMainTranscriptPerformanceDelta(m, "追加 ")
					if !followTail {
						mainTranscriptPerformanceWheel(m, index)
					}
					stableViewportScrollBenchmarkSink = m.View().Content
				}
				b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
				if m.diag.GlamourRenderCalls != glamour || !mainACPBlockContainsText(block, "追加") {
					b.Fatal("fixture reparsed stable Markdown or missed the streaming update")
				}
			})
		}
	}
}

func toolHistoryFrame(tb testing.TB, count int) *Model {
	tb.Helper()
	m := NewModel(Config{NoAnimation: true, ColorProfile: colorprofile.TrueColor})
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 52})
	m.liveTurn.Active = true
	var events []TranscriptEvent
	for i := range count {
		id := fmt.Sprintf("script-%d", i)
		events = append(events, TranscriptEvent{Kind: TranscriptEventTool, Scope: ACPProjectionMain, TurnID: "long-turn", ToolCallID: id, ToolName: "js_exec", ToolArgs: "return await fixture.search({query:'任务记录'})", ToolStatus: "completed", Final: true},
			TranscriptEvent{Kind: TranscriptEventTool, Scope: ACPProjectionMain, TurnID: "long-turn", ToolCallID: id + "-query", AnchorToolCallID: id, AnchorToolName: "js_exec", ToolName: "fixture__search", ToolArgs: fmt.Sprintf("query %d", i), ToolStatus: "completed", ToolOutput: "completed", Final: true},
			TranscriptEvent{Kind: TranscriptEventTool, Scope: ACPProjectionMain, TurnID: "long-turn", ToolCallID: id + "-cmd", ToolName: surfaceToolRunCommand, ToolArgs: fmt.Sprintf("echo test-%d", i), ToolOutput: strings.Repeat("command response\n", 10), Final: true, ToolStatus: "completed"})
	}
	m.Update(TranscriptEventsMsg{Events: events})
	appendMainTranscriptPerformanceDelta(m, "live output")
	_ = m.View()
	if len(m.viewportStyledLines) < count {
		tb.Fatal("missing historical tool output")
	}
	return m
}

func TestMainTranscriptToolHistory(t *testing.T) {
	m := toolHistoryFrame(t, 20)
	before := strings.Join(m.viewportPlainLines, "\n")
	appendMainTranscriptPerformanceDelta(m, "滚动更新")
	_ = m.View()
	after := strings.Join(m.viewportPlainLines, "\n")
	if !strings.Contains(before, "test-19") || !strings.Contains(after, "滚动更新") || !strings.Contains(after, "test-0") {
		t.Fatalf("tool or stream missing from %d rendered rows", len(m.viewportPlainLines))
	}
}

func BenchmarkMainTranscriptToolHistory(b *testing.B) {
	for _, count := range []int{12, 96, 384} {
		b.Run(fmt.Sprintf("scripts=%d", count), func(b *testing.B) {
			m := toolHistoryFrame(b, count)
			b.ReportAllocs()
			for b.Loop() {
				appendMainTranscriptPerformanceDelta(m, "更新 ")
				stableViewportScrollBenchmarkSink = m.View().Content
			}
			b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
		})
	}
}

func TestScriptPreviewTracksPresentation(t *testing.T) {
	var cache scriptPreviews
	m := NewModel(Config{ColorProfile: colorprofile.TrueColor})
	ctx := m.blockRenderContext(90)
	for _, tc := range []struct {
		source string
		budget int
	}{
		{"return 1", 70}, {"return 'message' // more context", 70}, {"return 'message' // more context", 10}, {"return 22", 10},
	} {
		for _, plain := range []bool{false, true} {
			ctx.Theme = tuikit.ResolveThemeWithState(true, plain, colorprofile.TrueColor)
			ctx.ThemeKey = ""
			want := styleScriptSourcePreview(ctx, tc.source, tc.budget, tc.budget)
			if got := cache.render(ctx, "call", tc.source, tc.budget, tc.budget); got != want || len(cache) != 1 {
				t.Fatalf("stale preview %q, want %q", got, want)
			}
		}
	}
}

func TestStreamingViewportMatchesMaterializedTail(t *testing.T) {
	m, _ := newMainTranscriptPerformanceModel(t, 32, true)
	for _, width := range []int{180, 85} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 32})
		for _, show := range []bool{false, true} {
			m.viewportScrollbarVisibleUntil = time.Time{}
			if show {
				m.touchViewportScrollbar()
			}
			appendMainTranscriptPerformanceDelta(m, strings.Repeat("中文 👩‍💻 output ", 8))
			if !m.viewportContentStale || !m.isViewportFollowTail() {
				t.Fatal("fixture did not stream into a deferred viewport")
			}
			got := m.renderViewportView()
			m.materializeViewportContentIfStale()
			if want := m.renderViewportView(); got != want {
				t.Fatalf("deferred tail and materialized rows differ at width=%d scrollbar=%v", width, show)
			}
		}
	}
}

func BenchmarkMainTranscriptManyTurns(b *testing.B) {
	for _, turns := range []int{8, 128, 512} {
		b.Run(fmt.Sprint(turns), func(b *testing.B) {
			m := newLongHistoryPerformanceModel(b, turns)
			m.liveTurn.Active = true
			appendMainTranscriptPerformanceDelta(m, "live")
			_ = m.View()
			b.ReportAllocs()
			for b.Loop() {
				appendMainTranscriptPerformanceDelta(m, "streaming ")
				stableViewportScrollBenchmarkSink = m.View().Content
			}
			if !strings.Contains(stableViewportScrollBenchmarkSink, "streaming") {
				b.Fatal("active output missing from the visible frame")
			}
			b.ReportMetric(float64(len(m.viewportStyledLines)), "rows")
		})
	}
}

// Measure one full Update through View per chunk, excluding timer waits.
// Report the mean of per-stream P95s and budget overruns without timing gates.
func BenchmarkMainTranscriptAlternatingComplexLists(b *testing.B) {
	for _, tc := range []struct{ name, nested string }{
		{"quote", "  > quoted text %03d\n\n"},
		{"fence", "  ~~~text\n  code %03d\n  ~~~\n\n"},
	} {
		for _, groups := range []int{64, 128} {
			b.Run(fmt.Sprintf("%s/groups=%d", tc.name, groups), func(b *testing.B) {
				var chunks []string
				for i := range groups {
					chunks = append(chunks, fmt.Sprintf("- **Item %03d**\n\n", i), fmt.Sprintf(tc.nested, i),
						fmt.Sprintf("Outside paragraph %03d explaining the preceding list item.\n\n", i))
				}
				frames := make([]time.Duration, len(chunks))
				var p95 time.Duration
				var overBudget int
				b.ReportAllocs()
				for b.Loop() {
					clearGlamourCache()
					m := NewModel(Config{
						NoAnimation: true, ColorProfile: colorprofile.TrueColor,
						StreamTickInterval: streamSmoothingTickIntervalDefault,
					})
					m.Update(tea.WindowSizeMsg{Width: 104, Height: 40})
					m.liveTurn.Active = true
					before := m.diag.BlockRenderCallsByKind[BlockMainACPTurn]
					for i, chunk := range chunks {
						start := time.Now()
						appendMainTranscriptPerformanceDelta(m, chunk)
						stableViewportScrollBenchmarkSink = m.View().Content
						frames[i] = time.Since(start)
						if frames[i] > 16*time.Millisecond {
							overBudget++
						}
					}
					if got := m.diag.BlockRenderCallsByKind[BlockMainACPTurn] - before; got != uint64(len(chunks)) {
						b.Fatalf("rendered %d blocks for %d chunks", got, len(chunks))
					}
					slices.Sort(frames)
					p95 += frames[(len(frames)*95-1)/100]
				}
				b.ReportMetric(float64(len(chunks)), "frames/op")
				b.ReportMetric(float64(p95.Microseconds())/float64(b.N), "p95-us")
				b.ReportMetric(float64(overBudget)/float64(b.N), "over16ms/op")
			})
		}
	}
}
