package cli

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
)

func TestTUIRenderFPS(t *testing.T) {
	t.Setenv("CAELIS_TUI_RENDER_FPS", "")
	want := 0
	if runtime.GOOS == "windows" {
		want = 120
	}
	if got := tuiRenderFPS(); got != want {
		t.Fatalf("default cap = %d, want %d", got, want)
	}
	t.Setenv("CAELIS_TUI_RENDER_FPS", "30")
	if got := tuiRenderFPS(); got != 30 {
		t.Fatalf("explicit cap = %d, want 30", got)
	}
}

func TestTUIProgramOptionsOnlyAddsFPSWhenConfigured(t *testing.T) {
	defaultOptions := tuiProgramOptions(strings.NewReader(""), io.Discard, context.Background(), 0)
	if got := len(defaultOptions); got != 4 {
		t.Fatalf("default program options = %d, want 4", got)
	}

	configuredOptions := tuiProgramOptions(strings.NewReader(""), io.Discard, context.Background(), 30)
	if got := len(configuredOptions); got != 5 {
		t.Fatalf("configured program options = %d, want 5", got)
	}
}
