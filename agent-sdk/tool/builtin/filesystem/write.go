package filesystem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/internal/toolpresentation"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/toolutil"
)

const WriteToolName = names.Write

type WriteTool struct {
	runtime sandbox.Runtime
}

func NewWrite(runtime sandbox.Runtime) (*WriteTool, error) {
	resolvedRuntime, err := runtimeOrDefault(runtime)
	if err != nil {
		return nil, err
	}
	return &WriteTool{runtime: resolvedRuntime}, nil
}

func (t *WriteTool) Definition() tool.Definition {
	return tool.Definition{
		Name:         WriteToolName,
		Description:  "Create a new file or intentionally replace the full contents of one file. Prefer Patch for localized edits to existing files because Write overwrites the entire target. Include if_revision when replacing a file previously read.",
		OutputSchema: map[string]any{"type": "object"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "minLength": 1, "description": "Target file."},
				"content": map[string]any{"type": "string", "description": "Full new contents."},
				"if_revision": map[string]any{
					"type":        "string",
					"description": "Revision guard from Read.",
				},
			},
			"required":             []string{"path", "content"},
			"additionalProperties": false,
		},
	}
}

func (t *WriteTool) Call(ctx context.Context, call tool.Call) (tool.Result, error) {
	if err := ctx.Err(); err != nil {
		return tool.Result{}, err
	}
	args, err := toolutil.DecodeArgs(call)
	if err != nil {
		return tool.Result{}, err
	}
	if err := tool.RejectUnknownArgs(args, "path", "content", "if_revision"); err != nil {
		return tool.Result{}, err
	}
	fsys := fileSystemFromRuntime(t.runtime, call.Metadata)
	plan, err := applyFileMutation(ctx, fsys, args, planWriteMutation)
	if err != nil {
		return tool.Result{}, err
	}
	change := plan.describeChange()
	payload := map[string]any{
		"path":     plan.path,
		"changed":  plan.before != plan.after || plan.created,
		"summary":  mutationSummary(plan.created, change.AddedLines, change.RemovedLines),
		"revision": change.Revision,
	}
	toolpresentation.Write(ctx, change, len(plan.after), lineCount(plan.after))
	return toolutil.JSONResult(payload)
}

type mkdirAllFileSystem interface {
	MkdirAll(path string, perm os.FileMode) error
}

func createWorkspaceParentDirs(fsys sandbox.FileSystem, target string) error {
	mkdirer, ok := fsys.(mkdirAllFileSystem)
	if !ok {
		return nil
	}
	cwd, err := fsys.Getwd()
	if err != nil {
		return err
	}
	cwd = filepath.Clean(cwd)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(cwd, target)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		//nolint:nilerr // Parent creation is optional outside a workspace-relative path; the write owns its final error.
		return nil
	}
	parent := filepath.Dir(target)
	if parent == "." || parent == target || parent == cwd {
		return nil
	}
	// Existing parents require no write authority. A workspace-relative
	// name can resolve through a link into an approved external directory.
	if _, err := fsys.Stat(parent); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return mutationError("stat", parent, err)
	}
	return mutationError("mkdir", parent, mkdirer.MkdirAll(parent, 0o755))
}

func lineCount(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

func mutationSummary(created bool, added int, removed int) string {
	action := "updated"
	if created {
		action = "created"
	}
	return action + " (" + lineDeltaSummary(added, removed) + ")"
}

func lineDeltaSummary(added int, removed int) string {
	switch {
	case added > 0 && removed > 0:
		return fmt.Sprintf("+%d/-%d lines", added, removed)
	case added > 0:
		return fmt.Sprintf("+%d lines", added)
	case removed > 0:
		return fmt.Sprintf("-%d lines", removed)
	default:
		return "no line changes"
	}
}

var _ tool.Tool = (*WriteTool)(nil)
