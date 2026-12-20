//go:build !linux

package tuiapp

import (
	"bytes"
	"os/exec"
)

func runClipboardWriter(cmd *exec.Cmd) (string, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}
