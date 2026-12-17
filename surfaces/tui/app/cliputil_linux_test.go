package tuiapp

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRunClipboardCommandReturnsBeforeOwnershipEnds(t *testing.T) {
	// The owner inherits stderr, but cannot serve the selection until we open
	// the FIFO after the foreground writer returns.
	paste := filepath.Join(t.TempDir(), "paste")
	if err := unix.Mkfifo(paste, 0600); err != nil {
		t.Fatal(err)
	}
	const script = `
IFS= read -r selection || exit 1
(printf serving >&2 && printf %s "$selection") >"$1" &
`
	const text = "selected 中文"
	done := make(chan error, 1)
	go func() {
		done <- runClipboardCommand(clipboardCommand{name: "sh", args: []string{"-c", script, "writer", paste}}, text+"\n")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("copy failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("copy waited for the selection owner")
	}

	f, err := os.OpenFile(paste, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(text))
	if _, err := io.ReadFull(f, buf); err != nil || string(buf) != text {
		t.Fatalf("paste after copy = %q, %v", buf, err)
	}
}

func TestRunClipboardCommandKeepsWriterFailure(t *testing.T) {
	err := runClipboardCommand(clipboardCommand{
		name: "sh", args: []string{"-c", "echo unavailable >&2; exit 23"}, label: "writer",
	}, "selection")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 || !strings.Contains(err.Error(), "writer: unavailable:") {
		t.Fatalf("clipboard error = %v", err)
	}
}
