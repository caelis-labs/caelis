package filesystem

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestWriteToolCreatesWorkspaceParentDirectories(t *testing.T) {
	dir := t.TempDir()
	writeTool, err := NewWrite(fakeRuntime{defaultFS: hostFileSystem{cwd: dir}})
	if err != nil {
		t.Fatalf("NewWrite() error = %v", err)
	}

	runWrite(t, writeTool, map[string]any{
		"path":    "pkg/generated/calculator.py",
		"content": "print('ok')\n",
	})

	target := filepath.Join(dir, "pkg", "generated", "calculator.py")
	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", target, err)
	}
	if string(content) != "print('ok')\n" {
		t.Fatalf("content = %q, want written file", string(content))
	}
}

func TestWriteToolReturnsRevision(t *testing.T) {
	dir := t.TempDir()
	writeTool, err := NewWrite(fakeRuntime{defaultFS: hostFileSystem{cwd: dir}})
	if err != nil {
		t.Fatalf("NewWrite() error = %v", err)
	}
	payload := runWritePayload(t, writeTool, map[string]any{
		"path":    "notes.txt",
		"content": "hello\n",
	})
	revision, _ := payload["revision"].(string)
	if !strings.HasPrefix(revision, "sha256:") {
		t.Fatalf("WRITE revision = %q, want sha256 revision", revision)
	}
}

func TestWriteToolRejectsStaleRevision(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(path, []byte("current\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	writeTool, err := NewWrite(fakeRuntime{defaultFS: hostFileSystem{cwd: dir}})
	if err != nil {
		t.Fatalf("NewWrite() error = %v", err)
	}

	err = callWrite(writeTool, map[string]any{
		"path":        "notes.txt",
		"content":     "stale replacement\n",
		"if_revision": "sha256:stale",
	})
	var toolErr *tool.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != tool.ErrorCodeStaleRevision {
		t.Fatalf("WRITE error = %T %v, want stale revision", err, err)
	}
	if got, want := readTestFile(t, path), "current\n"; got != want {
		t.Fatalf("content changed after rejected WRITE: %q", got)
	}
}

func TestWriteToolDoesNotCreateParentsOutsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "missing", "outside.txt")
	writeTool, err := NewWrite(fakeRuntime{defaultFS: hostFileSystem{cwd: dir}})
	if err != nil {
		t.Fatalf("NewWrite() error = %v", err)
	}

	err = callWrite(writeTool, map[string]any{
		"path":    outside,
		"content": "nope\n",
	})
	if err == nil {
		t.Fatal("WRITE error = nil, want missing outside parent to remain an error")
	}
	if _, statErr := os.Stat(filepath.Dir(outside)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("outside parent stat error = %v, want not exist", statErr)
	}
}

func TestWriteToolMissingTargetWithRevisionReportsCreationGuard(t *testing.T) {
	dir := t.TempDir()
	writeTool, err := NewWrite(fakeRuntime{defaultFS: hostFileSystem{cwd: dir}})
	if err != nil {
		t.Fatalf("NewWrite() error = %v", err)
	}

	err = callWrite(writeTool, map[string]any{
		"path":        "new.txt",
		"content":     "hello\n",
		"if_revision": "sha256:abcdef",
	})
	var toolErr *tool.ToolError
	if !errors.As(err, &toolErr) {
		t.Fatalf("WRITE error = %T %v, want ToolError", err, err)
	}
	if toolErr.Code != tool.ErrorCodeNotFound {
		t.Fatalf("WRITE error code = %s, want %s: %v", toolErr.Code, tool.ErrorCodeNotFound, err)
	}
	text := err.Error()
	if !strings.Contains(text, "target does not exist") || !strings.Contains(text, "omit if_revision") {
		t.Fatalf("WRITE error = %q, want missing-target creation guard guidance", text)
	}
	if strings.Contains(text, "changed since it was read") || strings.Contains(text, filepath.Join(dir, "new.txt")) {
		t.Fatalf("WRITE error used stale-read wording or leaked path: %q", text)
	}
}

func runWrite(t *testing.T, writeTool *WriteTool, args map[string]any) {
	t.Helper()
	if err := callWrite(writeTool, args); err != nil {
		t.Fatalf("WRITE error = %v", err)
	}
}

func runWritePayload(t *testing.T, writeTool *WriteTool, args map[string]any) map[string]any {
	t.Helper()
	input, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	result, err := writeTool.Call(context.Background(), tool.Call{Input: input})
	if err != nil {
		t.Fatalf("WRITE error = %v", err)
	}
	return filesystemToolPayload(t, result)
}

func callWrite(writeTool *WriteTool, args map[string]any) error {
	input, err := json.Marshal(args)
	if err != nil {
		return err
	}
	_, err = writeTool.Call(context.Background(), tool.Call{Input: input})
	return err
}

type deniedMutationFS struct {
	hostFileSystem
	phase string
	cause *os.PathError
}

func (f deniedMutationFS) Stat(path string) (os.FileInfo, error) {
	if f.phase == "stat" {
		return nil, f.cause
	}
	return f.hostFileSystem.Stat(path)
}
func (f deniedMutationFS) ReadFile(path string) ([]byte, error) {
	if f.phase == "read" {
		return nil, f.cause
	}
	return f.hostFileSystem.ReadFile(path)
}
func (f deniedMutationFS) WriteFile(string, []byte, os.FileMode) error { return f.cause }
func (f deniedMutationFS) MkdirAll(string, os.FileMode) error          { return f.cause }

func TestFileMutationsKeepOSOperationPathAndCause(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ally-keyboard.desktop")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"stat", "read", "write", "mkdir"} {
		t.Run(phase, func(t *testing.T) {
			path, failedPath := target, target
			if phase == "mkdir" {
				failedPath = filepath.Join(dir, "missing")
				path = filepath.Join(failedPath, "file")
			}
			cause := &os.PathError{Op: "open", Path: failedPath, Err: os.ErrPermission}
			rt := fakeRuntime{defaultFS: deniedMutationFS{hostFileSystem{cwd: dir}, phase, cause}}
			write, err := NewWrite(rt)
			if err != nil {
				t.Fatal(err)
			}
			patch, err := NewPatch(rt)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Write", "Patch"} {
				var edit tool.Tool = write
				args := map[string]any{"path": path, "content": "new"}
				if name == "Patch" {
					if phase == "mkdir" {
						continue
					}
					edit = patch
					args = map[string]any{"path": path, "edits": []map[string]string{{"old": "old", "new": "new"}}}
				}
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				_, err = edit.Call(t.Context(), tool.Call{Name: name, Input: raw})
				var pe *os.PathError
				if !errors.Is(err, os.ErrPermission) || !errors.As(err, &pe) || pe != cause || !strings.Contains(err.Error(), phase) || !strings.Contains(err.Error(), cause.Error()) || strings.Contains(err.Error(), "require_escalated") {
					t.Fatalf("%s lost %s error: %v", name, phase, err)
				}
			}
		})
	}
}
