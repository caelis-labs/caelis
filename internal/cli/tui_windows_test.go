package cli

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	tuiapp "github.com/caelis-labs/caelis/surfaces/tui/app"
)

// Run the real Bubble Tea input reader and renderer in the host's 80x24
// ConPTY. Check output transitions, without timing gates on shared runners.
func TestWindowsViewportConPTY(t *testing.T) {
	if os.Getenv("CAELIS_TEST_VIEWPORT_CHILD") == "1" {
		t.Setenv("CAELIS_THEME", "catppuccin-mocha")
		cfg := tuiapp.Config{NoAnimation: true, ColorProfile: colorprofile.TrueColor, RenderFPS: tuiRenderFPS()}
		opts := tuiProgramOptions(os.Stdin, os.Stdout, t.Context(), cfg.RenderFPS)
		program := tea.NewProgram(tuiapp.NewModel(cfg), append(opts, tea.WithColorProfile(cfg.ColorProfile), tea.WithoutSignalHandler())...)
		go program.Send(tuiapp.LogChunkMsg{Chunk: strings.Repeat("earlier viewport row\n", 40) + strings.Repeat("latest viewport row\n", 18) + "ready for input\n"})
		if _, err := program.Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := host.New(host.Config{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, err := rt.Start(ctx, sandbox.CommandRequest{
		Command: "$env:CAELIS_TEST_VIEWPORT_CHILD='1'; & '" + strings.ReplaceAll(exe, "'", "''") + "' '-test.run=^TestWindowsViewportConPTY$' '-test.timeout=30s'",
		TTY:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cursor sandbox.OutputCursor
	expect := func(input, want string) {
		t.Helper()
		if err := session.WriteInput(ctx, []byte(input)); err != nil {
			t.Fatal(err)
		}
		var output strings.Builder
		for !strings.Contains(output.String(), want) {
			obs, err := session.AwaitOutput(ctx, cursor)
			if err != nil {
				t.Fatalf("waiting for %q: %v, output %q", want, err, output.String())
			}
			stdout, _, next, _, err := session.ReadOutput(ctx, cursor.Stdout, 0)
			if err != nil {
				t.Fatal(err)
			}
			output.Write(stdout)
			cursor.Stdout = next
			if !obs.Status.Running {
				t.Fatalf("terminal exited waiting for %q: %q", want, output.String())
			}
		}
	}
	expect("", "ready for input")
	expect("昛", "昛")
	expect("昝", "昝")
	expect("\x1b[5~", "earlier viewport row")
	expect("\x1b[6~", "ready for input")
}
