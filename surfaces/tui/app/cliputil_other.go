//go:build !windows

package tuiapp

import (
	"context"
	"fmt"
)

func hasWindowsClipboardImage() bool { return false }
func pasteNativeWindowsImage(context.Context) ([]string, string, error) {
	return nil, "", fmt.Errorf("Windows clipboard unavailable")
}
func readWindowsClipboardText(context.Context) (string, error) {
	return "", fmt.Errorf("Windows clipboard unavailable")
}

func writeWindowsClipboardText(text string) error {
	return fmt.Errorf("windows clipboard write is unsupported on %s", clipboardGOOS)
}
