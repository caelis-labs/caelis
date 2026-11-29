package sessionprofile

import "github.com/caelis-labs/caelis/agent-sdk/tool/codemode"

// NativeToolNames returns an independent copy of the default workspace tool
// selection for workspace-write profiles. Assembly retains SDK tool order.
func NativeToolNames() []string {
	return []string{
		"Read", "ViewImage", "Write", "Patch", "Glob", "Grep", "RunCommand", "Task", codemode.ToolName,
	}
}
