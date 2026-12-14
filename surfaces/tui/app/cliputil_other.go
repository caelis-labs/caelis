//go:build !windows

package tuiapp

import (
	"context"
	"fmt"
)

func hasWindowsClipboardImage() bool { return false }
func pasteNativeWindowsImage(context.Context) ([]string, string, error) {
	return nil, "", fmt.Errorf("cannot read the Windows clipboard on %s", clipboardGOOS)
}
func readWindowsClipboardText(context.Context) (string, error) {
	return "", fmt.Errorf("cannot read the Windows clipboard on %s", clipboardGOOS)
}

func writeWindowsClipboardText(text string) error {
	return fmt.Errorf("windows clipboard write is unsupported on %s", clipboardGOOS)
}
