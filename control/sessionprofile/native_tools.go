package sessionprofile

import (
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/names"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
)

// NativeToolNames returns an independent copy of the default workspace tool
// selection for workspace-write profiles. Assembly retains SDK tool order.
func NativeToolNames() []string {
	return []string{
		names.Read, names.ViewImage, names.Write, names.Patch, names.Glob, names.Grep,
		names.RunCommand, names.Task, codemode.ToolName, names.Listen,
	}
}

// WorkspaceToolSelection intersects the legacy native_tools filter with fs
// and shell. Task participates in the legacy declaration order and the Host
// supplies it independently when it is absent from this selection.
func (p Profile) WorkspaceToolSelection() []string {
	fs, shell := p.HasToolSet(ToolSetFS), p.HasToolSet(ToolSetShell)
	if !fs && !shell {
		return nil
	}
	return slices.DeleteFunc(NativeToolNames(), func(name string) bool {
		if p.NativeTools != nil && !slices.Contains(p.NativeTools, name) {
			return true
		}
		switch name {
		case names.Task:
			return false
		case names.RunCommand:
			return !shell
		default:
			return !fs
		}
	})
}
