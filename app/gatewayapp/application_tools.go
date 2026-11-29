package gatewayapp

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	skilltool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/skill"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// tools assembles one desired revision for both provider requests and the
// Runtime's Code Mode directory. MCP and Skill sources are selected separately.
func (r *applicationTurnResolver) tools(ctx context.Context, profile sessionprofile.Profile, capabilities *applicationCapabilities) ([]tool.Tool, string, error) {
	store := r.composition.authorities.sessionProfiles
	var tools []tool.Tool
	if profile.HasToolSet(sessionprofile.ToolSetNative) {
		native, err := newApplicationNativeTools(r.execution, profile.NativeTools)
		if err != nil {
			return nil, "", err
		}
		tools = append(tools, native...)
	}
	if profile.HasToolSet(sessionprofile.ToolSetResources) {
		for _, resource := range newApplicationResourceTools(store, r.binding, r.composition.workspace.CWD) {
			tools = append(tools, applicationBoundResourceTool{Tool: resource, runtime: r.execution})
		}
	}
	var hasCodeMode, hasTask bool
	for _, entry := range tools {
		switch entry.Definition().Name {
		case codemode.ToolName:
			hasCodeMode = true
		case tasktool.ToolName:
			hasTask = true
		}
	}
	// Inline Code Mode reaches deferred MCP tools, and Task observes yielded
	// execution. The workspace-backed js_exec adds file sources when selected.
	if !hasCodeMode {
		tools = append(tools, &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}})
	}
	if !hasTask {
		tools = append(tools, tasktool.New())
	}
	tools = append(tools, applicationLeasedTool{
		Tool: skilltool.New(skilltool.Config{ResolveCatalog: r.liveSkillCatalog}), store: store, scope: r.binding.Scope,
	})
	var guidance string
	if profile.HasToolSet(sessionprofile.ToolSetCollaboration) {
		children := r.composition.applicationChildren
		collaborationTools, err := children.tools(ctx)
		if err != nil {
			return nil, "", err
		}
		guidance = r.composition.collaborationInstructions(ctx, children.active, collaborationTools)
		tools = append(tools, collaborationTools...)
	}
	if mcpSource, ok := capabilities.source.(applicationMCPSource); ok {
		tools = append(tools, mcpSource.PrefixTools()...)
	}
	return tools, guidance, nil
}
