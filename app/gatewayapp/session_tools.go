package gatewayapp

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/plan"
	skilltool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/skill"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// sessionTools selects the same SDK definitions for all Session configurations.
func sessionTools(exec sandbox.Runtime, profile sessionprofile.Profile, resolveSkills func(context.Context) (skill.Catalog, error), revisions *sessionRevisions) ([]tool.Tool, error) {
	var tools []tool.Tool
	if selected := profile.WorkspaceToolSelection(); len(selected) != 0 {
		native, err := workspaceTools(exec, selected)
		if err != nil {
			return nil, err
		}
		tools = append(tools, native...)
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
	var loader tool.Tool = skilltool.New(skilltool.Config{ResolveCatalog: resolveSkills})
	if revisions != nil {
		loader = scopedTool{Tool: loader, store: revisions.composition.authorities.sessionProfiles, scope: revisions.binding.Scope}
	}
	tools = append(tools, loader)
	if profile.HasToolSet(sessionprofile.ToolSetWeb) {
		fetch, err := web.NewFetch(web.FetchConfig{})
		if err != nil {
			return nil, err
		}
		tools = append(tools, web.NewSearch(), fetch)
	}
	if profile.HasToolSet(sessionprofile.ToolSetPlanning) {
		tools = append(tools, plan.New())
	}
	enableDesktopWorldJSONOutput(tools)
	return tools, nil
}
