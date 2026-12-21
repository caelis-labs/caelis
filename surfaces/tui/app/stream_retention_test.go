package tuiapp

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/surfaces/tui/tuikit"
)

func TestBoundedToolTerminalOutputRetainsOnlyOversizedTail(t *testing.T) {
	if got := boundedToolTerminalOutput("one\ntwo\nthree"); got != "one\ntwo\nthree" {
		t.Fatalf("small output changed: %q", got)
	}
	large := strings.Repeat("line\n", 100000)
	got := boundedToolTerminalOutput(large)
	if len([]byte(got)) > toolTerminalOutputBytes+len("[Earlier output omitted]\n") {
		t.Fatalf("bounded output bytes = %d", len([]byte(got)))
	}
	if !strings.Contains(got, "line") || strings.Contains(got, "line\nline\nline\nline\nline\nline\nline\n") {
		t.Fatalf("output does not have a rolling tail: %q", got)
	}
}

func TestActiveNarrativeBufferBoundsLongStream(t *testing.T) {
	const marker = "[Earlier narrative omitted]\n"
	const paragraph = "**流式内容** with `code`.\n\n"
	var block MainACPTurnBlock
	source := newNarrativeSourceIdentity("long-markdown", "", "")
	raw := strings.Repeat(paragraph, activeNarrativeDisplayBytes/len(paragraph))
	block.AppendStreamEvent(SEAssistant, raw, source)
	if got := block.Events[0].Text; got != raw {
		t.Fatalf("append below limit changed %d bytes into %d", len(raw), len(got))
	}
	block.AppendStreamEvent(SEAssistant, paragraph, source)
	raw += paragraph
	minimumStart := len(raw) - (activeNarrativeDisplayBytes - activeNarrativeRetentionSlack - len(marker))
	paragraphStart := (minimumStart + len(paragraph) - 1) / len(paragraph) * len(paragraph)
	want := marker + raw[paragraphStart:]
	if got := block.Events[0].Text; got != want || len(got) > activeNarrativeDisplayBytes {
		t.Fatalf("first rollover retained %d bytes, want %d bytes starting at the paragraph boundary", len(got), len(want))
	}
	prefix := block.Events[0].ActiveBuffer.stablePrefixRaw
	if len(prefix) < activeNarrativeDisplayBytes/2 {
		t.Fatal("retention discarded the stable Markdown split")
	}
	for _, chunk := range []string{"雪\r\n\r\n", "尾", paragraph, "  "} {
		block.AppendStreamEvent(SEAssistant, chunk, source)
		want += strings.ReplaceAll(chunk, "\r\n", "\n")
		event := block.Events[0]
		if len(block.Events) != 1 || event.Text != want || event.ActiveBuffer.Text() != want {
			t.Fatalf("append %q retained %d events and %d display bytes, want one event with the exact %d-byte suffix", chunk, len(block.Events), len(event.Text), len(want))
		}
		if event.ActiveBuffer.stablePrefixRaw != prefix {
			t.Fatal("a small append changed the retained stable Markdown prefix")
		}
	}
}

func TestActiveNarrativeRolloverWithoutParagraphsPreservesUTF8(t *testing.T) {
	var block MainACPTurnBlock
	source := newNarrativeSourceIdentity("long-unbroken-line", "", "")
	raw := strings.Repeat("界", activeNarrativeDisplayBytes/3)
	block.AppendStreamEvent(SEAssistant, raw, source)
	block.AppendStreamEvent(SEAssistant, "尾", source)
	got := block.Events[0].Text
	limit := activeNarrativeDisplayBytes - activeNarrativeRetentionSlack
	want := narrativeOmissionMarker + strings.Repeat("界", (limit-len(narrativeOmissionMarker))/3-1) + "尾"
	if got != want || !utf8.ValidString(got) {
		t.Fatalf("rollover retained %d bytes, want a valid UTF-8 suffix of %d bytes", len(got), len(want))
	}
}

func TestActiveNarrativeRolloverReusesRenderedPrefix(t *testing.T) {
	const fence = "```text\ninside fence\n\nsecond code line\n```\n\n"
	const paragraph = "**Rendered prefix**\n\n"
	const tail = "An unfinished paragraph with a trailing **markdown marker**. "
	var calls int
	ctx := BlockRenderContext{
		Width:                100,
		Theme:                tuikit.DefaultTheme(),
		ObserveGlamourRender: func() { calls++ },
	}
	block := NewMainACPTurnBlock("cache-rollover")
	source := newNarrativeSourceIdentity("cache-rollover", "", "")
	// A fence crosses the nominal cutoff. Its internal blank lines are not
	// paragraph boundaries, so the retained display must begin after it.
	const olderFence = "~~~text\n" + "earlier fenced content\n\n"
	older := olderFence + strings.Repeat("more code\n\n", activeNarrativeRetentionSlack/8) + "~~~\n\n"
	filler := strings.Repeat("    \n", (activeNarrativeDisplayBytes-len(older)-len(paragraph)-len(fence)-2*len(tail))/5)
	block.AppendStreamEvent(SEAssistant, older+filler+paragraph+fence+tail+tail, source)
	block.AppendStreamEvent(SEAssistant, "continue", source)
	rows := block.Render(ctx)
	plain := joinRenderedPlain(rows)
	if calls != 1 || !strings.Contains(plain, "inside fence") || !strings.Contains(plain, "second code line") || strings.Contains(plain, "```text") || strings.Contains(plain, "more code") {
		t.Fatalf("rollover did not render the retained Markdown, Glamour calls = %d", calls)
	}
	block.AppendStreamEvent(SEAssistant, " with new text\n\n"+paragraph, source)
	plain = joinRenderedPlain(block.Render(ctx))
	if calls != 1 || !strings.Contains(plain, "continue with new text") {
		t.Fatalf("a small append failed to reuse the post-rollover prefix, Glamour calls = %d", calls)
	}
}

func BenchmarkNarrativeAppendPastDisplayLimit(b *testing.B) {
	const paragraph = "A repeated **Markdown** paragraph with `code`.\n\n"
	var block MainACPTurnBlock
	source := newNarrativeSourceIdentity("long-markdown", "", "")
	block.AppendStreamEvent(SEAssistant, strings.Repeat(paragraph, activeNarrativeDisplayBytes/len(paragraph)+1), source)
	b.ReportAllocs()
	chunks := [...]string{paragraph, "Another repeated **paragraph**.\n\n"}
	next := 1
	for b.Loop() {
		block.AppendStreamEvent(SEAssistant, chunks[next], source)
		next = 1 - next
	}
}

func TestLogStreamBufferBoundsPartialLine(t *testing.T) {
	var buffer logStreamBuffer
	buffer.Append(strings.Repeat("界", logPartialMaxBytes))
	if got := len([]byte(buffer.Tail())); got > logPartialMaxBytes+len("[Earlier partial log omitted] ") {
		t.Fatalf("partial line bytes = %d", got)
	}
}
