//go:build !windows

package tuiapp

import (
	"context"
	"fmt"
)

func readNativeWindowsImage(context.Context, func(string)) (clipboardImage, error) {
	return clipboardImage{}, errClipboardImageRead
}
func readWindowsClipboardText(context.Context) (string, error) {
	return "", fmt.Errorf("cannot read the Windows clipboard on %s", clipboardGOOS)
}

func writeWindowsClipboardText(text string) error {
	return fmt.Errorf("windows clipboard write is unsupported on %s", clipboardGOOS)
}
