package tuiapp

import (
	"strings"
	"testing"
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
	var buffer activeNarrativeBuffer
	for range 10000 {
		buffer.Append("stream chunk\n")
	}
	if got := len([]byte(buffer.Text())); got > activeNarrativeDisplayBytes {
		t.Fatalf("narrative bytes = %d", got)
	}
}

func TestLogStreamBufferBoundsPartialLine(t *testing.T) {
	var buffer logStreamBuffer
	buffer.Append(strings.Repeat("界", logPartialMaxBytes))
	if got := len([]byte(buffer.Tail())); got > logPartialMaxBytes+len("[Earlier partial log omitted] ") {
		t.Fatalf("partial line bytes = %d", got)
	}
}
