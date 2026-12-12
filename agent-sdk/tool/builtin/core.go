package builtin

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/plan"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	skilltool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/skill"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
)

// CoreToolsConfig configures default core coding tools.
type CoreToolsConfig struct {
	Runtime      sandbox.Runtime
	Read         filesystem.ReadConfig
	SkillLoader  skill.Loader
	SkillCatalog skill.Catalog
	// ResolveSkillCatalog optionally supplies live Skills to the built-in tool.
	ResolveSkillCatalog func(context.Context) (skill.Catalog, error)
}

// BuildCoreTools constructs the default coding tool group, including js_exec.
// The embedding executable must route gojaexec.WorkerArgument to WorkerMain
// before host/configuration initialization; see gojaexec package documentation.
func BuildCoreTools(cfg CoreToolsConfig) ([]tool.Tool, error) {
	readTool, err := filesystem.NewRead(cfg.Read, cfg.Runtime)
	if err != nil {
		return nil, err
	}
	viewImageTool, err := filesystem.NewViewImage(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	listenTool, err := filesystem.NewListen(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	writeTool, err := filesystem.NewWrite(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	patchTool, err := filesystem.NewPatch(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	globTool, err := filesystem.NewGlob(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	searchTool, err := filesystem.NewSearch(cfg.Runtime)
	if err != nil {
		return nil, err
	}
	runCommandTool, err := shell.NewRunCommand(shell.RunCommandConfig{Runtime: cfg.Runtime})
	if err != nil {
		return nil, err
	}
	taskTool := task.New()
	planTool := plan.New()
	skillTool := skilltool.New(skilltool.Config{
		Loader:         cfg.SkillLoader,
		Catalog:        cfg.SkillCatalog,
		ResolveCatalog: cfg.ResolveSkillCatalog,
	})
	webSearchTool := web.NewSearch()
	webFetchTool, err := web.NewFetch(web.FetchConfig{})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{
		readTool, viewImageTool, writeTool, patchTool, globTool, searchTool, runCommandTool, taskTool, planTool,
		skillTool, webSearchTool, webFetchTool, &codemode.Tool{Name: codemode.ToolName, Executor: &gojaexec.Executor{}, Sandbox: cfg.Runtime}, listenTool,
	}, nil
}
