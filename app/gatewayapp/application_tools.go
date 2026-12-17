package gatewayapp

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/plan"
	skilltool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/skill"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// tools assembles one desired revision for both provider requests and the
// Runtime's Code Mode directory. MCP and Skill sources are selected separately.
func (r *applicationTurnResolver) tools(ctx context.Context, profile sessionprofile.Profile, capabilities *applicationCapabilities) ([]tool.Tool, string, error) {
	store := r.composition.authorities.sessionProfiles
	var tools []tool.Tool
	if selected := profile.WorkspaceToolSelection(); len(selected) != 0 {
		native, err := newApplicationNativeTools(r.execution, selected)
		if err != nil {
			return nil, "", err
		}
		tools = append(tools, native...)
	}
	if profile.HasToolSet(sessionprofile.ToolSetArtifacts) {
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
	if profile.HasToolSet(sessionprofile.ToolSetWeb) {
		fetch, err := web.NewFetch(web.FetchConfig{})
		if err != nil {
			return nil, "", err
		}
		tools = append(tools, web.NewSearch(), fetch)
	}
	if profile.HasToolSet(sessionprofile.ToolSetPlanning) {
		tools = append(tools, plan.New())
	}
	var guidance string
	if profile.HasToolSet(sessionprofile.ToolSetCollaboration) {
		children := r.composition.applicationChildren
		identity := r.composition.spawnedCollaboratorIdentity(ctx, children.active)
		collaborationTools, err := children.tools(ctx, identity)
		if err != nil {
			return nil, "", err
		}
		guidance = collaborationInstructions(children.active, identity, collaborationTools)
		tools = append(tools, collaborationTools...)
	}
	if mcpSource, ok := capabilities.source.(applicationMCPSource); ok {
		tools = append(tools, mcpSource.PrefixTools()...)
	}
	enableDesktopWorldJSONOutput(tools)
	return tools, guidance, nil
}
