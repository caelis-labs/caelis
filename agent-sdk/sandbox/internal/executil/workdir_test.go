package executil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

func TestValidateCommandWorkDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCommandWorkDir(dir); err != nil {
		t.Fatalf("valid directory: %v", err)
	}
	for _, tc := range []struct{ path, want string }{
		{file, "is not a directory"},
		{filepath.Join(dir, "missing"), "does not exist"},
	} {
		err := ValidateCommandWorkDir(tc.path)
		if !errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ValidateCommandWorkDir(%q) = %v, want %q", tc.path, err, tc.want)
		}
	}
}

func TestCommandWorkDirStartErrorRechecksDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workdir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	launchErr := &os.PathError{Op: "fork/exec", Path: "/bin/bash", Err: os.ErrNotExist}
	if err := CommandWorkDirStartError(dir, launchErr); !errors.Is(err, launchErr) || errorcode.Is(err, errorcode.InvalidArgument) {
		t.Fatalf("valid workdir changed the launch error: %v", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	err := CommandWorkDirStartError(dir, launchErr)
	if !errors.Is(err, launchErr) || !errorcode.Is(err, errorcode.InvalidArgument) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("removed workdir error = %v", err)
	}
}
