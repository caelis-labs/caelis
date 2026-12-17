package tuiapp

// cliputil.go transplants WSL detection and clipboard utilities from the
// legacy internal/cli/cliputil package.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/aymanbagabas/go-osc52/v2"
	"github.com/caelis-labs/caelis/platform/winproc"
)

type clipboardCommand struct {
	onData  func()
	onImage func(string)
	name    string
	args    []string
	label   string
	timeout time.Duration
	stage   func(string) string
	limit   int
}

var (
	clipboardGOOS           = runtime.GOOS
	clipboardGetenv         = os.Getenv
	clipboardReadFile       = os.ReadFile
	clipboardRunCommand     = runClipboardCommand
	clipboardWriteWindows   = writeWindowsClipboardText
	clipboardOSC52Writer    io.Writer
	clipboardCommandTimeout = 2 * time.Second
	clipboardOpenTerminal   = func() (io.WriteCloser, error) {
		return os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	}
)

func isWSL() bool {
	if strings.Contains(strings.ToLower(clipboardGetenv("WSL_DISTRO_NAME")), "wsl") {
		return true
	}
	if strings.Contains(strings.ToLower(clipboardGetenv("WSL_INTEROP")), "wsl") {
		return true
	}
	data, err := clipboardReadFile("/proc/version")
	if err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft") {
		return true
	}
	return false
}

func defaultReadClipboardText(ctx context.Context) (string, error) {
	if isWSL() {
		out, err := runClipboardOutputCommand(ctx, clipboardCommand{name: "powershell.exe", args: []string{"-NoProfile", "-Command", "Get-Clipboard"}, label: "WSL clipboard text reader"})
		return strings.TrimRight(string(out), "\r\n"), err
	}
	return nativeReadText(ctx)
}

func defaultWriteClipboardText(text string) error {
	if isWSL() {
		return wslWriteText(text)
	}
	return nativeWriteText(text)
}

func nativeReadText(ctx context.Context) (string, error) {
	if clipboardGOOS == "windows" {
		return readWindowsClipboardText(ctx)
	}
	cmds := readClipboardCommands()
	if len(cmds) == 0 {
		return "", fmt.Errorf("clipboard read is unsupported on %s", clipboardGOOS)
	}

	var errs []error
	for _, spec := range cmds {
		out, err := runClipboardOutputCommand(ctx, spec)
		if err == nil {
			return strings.TrimRight(string(out), "\r\n"), nil
		}
		errs = append(errs, err)
	}
	return "", joinClipboardErrors(errs)
}

func nativeWriteText(text string) error {
	if shouldPreferTerminalClipboard() {
		return writeOSC52ClipboardText(text)
	}
	if clipboardGOOS == "windows" {
		// clip.exe decodes stdin through the active code page; use CF_UNICODETEXT.
		return clipboardWriteWindows(text)
	}

	var errs []error
	for _, spec := range writeClipboardCommands() {
		err := clipboardRunCommand(spec, text)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}

	if err := writeOSC52ClipboardText(text); err != nil {
		errs = append(errs, err)
		return joinClipboardErrors(errs)
	}
	return nil
}

func readClipboardCommands() []clipboardCommand {
	switch clipboardGOOS {
	case "darwin":
		return []clipboardCommand{{name: "pbpaste"}}
	case "linux":
		cmds := make([]clipboardCommand, 0, 3)
		if clipboardGetenv("WAYLAND_DISPLAY") != "" {
			cmds = append(cmds, clipboardCommand{name: "wl-paste", args: []string{"--type", "text", "--no-newline"}})
		}
		cmds = append(cmds,
			clipboardCommand{name: "xclip", args: []string{"-selection", "clipboard", "-o"}},
			clipboardCommand{name: "xsel", args: []string{"--clipboard", "--output"}},
		)
		return cmds
	default:
		return nil
	}
}

func writeClipboardCommands() []clipboardCommand {
	switch clipboardGOOS {
	case "darwin":
		return []clipboardCommand{{name: "pbcopy"}}
	case "windows":
		return []clipboardCommand{{name: "clip.exe"}}
	case "linux":
		cmds := make([]clipboardCommand, 0, 3)
		if clipboardGetenv("WAYLAND_DISPLAY") != "" {
			cmds = append(cmds, clipboardCommand{name: "wl-copy"})
		}
		cmds = append(cmds,
			clipboardCommand{name: "xclip", args: []string{"-selection", "clipboard"}},
			clipboardCommand{name: "xsel", args: []string{"--clipboard", "--input"}},
		)
		return cmds
	default:
		return nil
	}
}

func runClipboardCommand(spec clipboardCommand, input string) error {
	timeout := clipboardCommandTimeoutFor(spec)
	ctx, cancel := clipboardCommandContext(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, spec.name, spec.args...)
	winproc.ConfigureHiddenConsole(cmd)
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return formatClipboardCommandError(spec, stderr.String(), fmt.Errorf("timed out after %s", timeout))
		}
		return formatClipboardCommandError(spec, stderr.String(), err)
	}
	return nil
}

func runClipboardOutputCommand(parent context.Context, spec clipboardCommand) ([]byte, error) {
	timeout := clipboardCommandTimeoutFor(spec)
	ctx, cancel := clipboardCommandContext(parent, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, spec.name, spec.args...)
	winproc.ConfigureHiddenConsole(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	var out clipboardBuffer
	out.limit = spec.limit
	out.onImage = spec.onImage
	out.onData = spec.onData
	cmd.Stdout = &out
	err := cmd.Run()
	if out.exceeded {
		return nil, errClipboardImageResourceLimit
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, formatClipboardCommandError(spec, stderr.String(), fmt.Errorf("timed out after %s", timeout))
		}
		return nil, formatClipboardCommandError(spec, stderr.String(), err)
	}
	return out.buf.Bytes(), nil
}

// Bound helper output even when the clipboard owner misreports its format.
const clipboardMaxTransfer = clipboardImageMaxPixels*4 + (1 << 20)

type clipboardBuffer struct {
	onData   func()
	onImage  func(string)
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *clipboardBuffer) Write(data []byte) (int, error) {
	if b.limit > 0 && len(data) > b.limit-b.buf.Len() {
		b.exceeded = true
		return 0, errClipboardImageResourceLimit
	}
	if len(data) > 0 && b.onData != nil {
		b.onData()
		b.onData = nil
	}
	n, err := b.buf.Write(data)
	// macOS and WSL stream a two-line header before the binary payload.
	if b.onImage != nil {
		if key, kind, ok := bytes.Cut(b.buf.Bytes(), []byte("\n")); ok && bytes.Contains(kind, []byte("\n")) {
			if bytes.HasPrefix(kind, []byte("image\n")) {
				b.onImage(string(key))
			}
			b.onImage = nil
		}
	}
	return n, err
}

func clipboardCommandTimeoutFor(spec clipboardCommand) time.Duration {
	if spec.timeout > 0 {
		return spec.timeout
	}
	return clipboardCommandTimeout
}

func clipboardCommandContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

func formatClipboardCommandError(spec clipboardCommand, stderr string, err error) error {
	detail := strings.TrimSpace(stderr)
	if spec.stage != nil {
		detail = spec.stage(stderr)
	}
	if detail != "" {
		return fmt.Errorf("%s: %s: %w", spec.String(), detail, err)
	}
	return fmt.Errorf("%s: %w", spec.String(), err)
}

func (c clipboardCommand) String() string {
	if strings.TrimSpace(c.label) != "" {
		return strings.TrimSpace(c.label)
	}
	if len(c.args) == 0 {
		return c.name
	}
	return c.name + " " + strings.Join(c.args, " ")
}

func joinClipboardErrors(errs []error) error {
	joined := make([]error, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			joined = append(joined, err)
		}
	}
	return errors.Join(joined...)
}

func shouldPreferTerminalClipboard() bool {
	return clipboardGetenv("SSH_CONNECTION") != "" || clipboardGetenv("SSH_CLIENT") != "" || clipboardGetenv("SSH_TTY") != ""
}

func writeOSC52ClipboardText(text string) error {
	seq := osc52.New(text)
	if clipboardGetenv("STY") != "" && clipboardGetenv("TMUX") == "" {
		seq = seq.Screen()
	}

	out := clipboardOSC52Writer
	if out == nil {
		terminal, err := clipboardOpenTerminal()
		if err == nil {
			defer terminal.Close()
			out = terminal
		} else {
			out = os.Stderr
		}
	}
	if _, err := seq.WriteTo(out); err != nil {
		return fmt.Errorf("osc52 clipboard: %w", err)
	}
	return nil
}

func wslWriteText(text string) error {
	cmd := exec.Command("clip.exe")
	winproc.ConfigureHiddenConsole(cmd)
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}
