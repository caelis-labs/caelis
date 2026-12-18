package gatewayapp

import (
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func workspaceTools(exec sandbox.Runtime, nativeTools []string) ([]tool.Tool, error) {
	if exec == nil {
		return nil, fmt.Errorf("gatewayapp: workspace execution is unavailable")
	}
	if nativeTools == nil {
		nativeTools = sessionprofile.NativeToolNames()
	}
	selected := make(map[string]bool, len(nativeTools))
	for _, name := range nativeTools {
		selected[name] = true
	}
	all, err := builtin.BuildCoreTools(builtin.CoreToolsConfig{Runtime: exec})
	if err != nil {
		return nil, err
	}
	result := make([]tool.Tool, 0, len(selected))
	for _, one := range all {
		if selected[one.Definition().Name] {
			// In particular RunCommand stays the concrete SDK shell tool: the
			// Runtime uses its type to bind asynchronous Task and approval state.
			result = append(result, one)
		}
	}
	return result, nil
}
