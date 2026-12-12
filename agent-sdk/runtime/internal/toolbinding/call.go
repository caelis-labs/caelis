package toolbinding

import (
	"context"

	"github.com/caelis-labs/caelis/agent-sdk/internal/toolpresentation"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/plan"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/web"
)

// Dispatch carries Runtime-owned inputs alongside, not inside, a tool call.
type Dispatch struct {
	Model model.LLM
	Step  *tool.ModelStepRef
}

type runtimeCaller interface {
	RuntimeCall(Token, context.Context, tool.Call, Dispatch) (tool.Result, error)
}

// Call forwards dispatch inputs only through Runtime-owned wrappers. It never
// puts them in a tool call or context.
func Call(ctx context.Context, candidate tool.Tool, call tool.Call, dispatch Dispatch) (tool.Result, error) {
	if rt, ok := candidate.(runtimeCaller); ok {
		return rt.RuntimeCall(Token{}, ctx, call, dispatch)
	}
	// Only SDK-internal publishers can populate this observation. It carries
	// display fields independently of the bound tool's concrete type.
	o := Observed(ctx)
	switch builtin := candidate.(type) {
	case plan.Tool:
		return callPlan(builtin, call, o)
	case *plan.Tool:
		return callPlan(*builtin, call, o)
	}
	ctx = toolpresentation.With(ctx, func(details map[string]any) { o.BuiltinDisplay = details })
	if dispatch.Model != nil {
		switch native := candidate.(type) {
		case *web.SearchTool:
			return native.CallWithBackend(ctx, call, searchBackend(dispatch.Model))
		case *filesystem.ListenTool:
			if HideMediaReader(native, dispatch.Model) {
				return tool.Result{}, tool.NewError(tool.ErrorCodeUnsupported, "Listen requires audio input")
			}
		case *filesystem.ViewImageTool:
			return native.CallWithImageInput(ctx, call, !HideMediaReader(native, dispatch.Model))
		}
	}
	return candidate.Call(ctx, call)
}

func callPlan(builtin plan.Tool, call tool.Call, observation *Observation) (tool.Result, error) {
	result, update, err := builtin.CallWithUpdate(call)
	if err == nil {
		observation.PlanUpdate = &update
	}
	return result, err
}

func searchBackend(llm model.LLM) web.SearchBackend {
	var backend web.SearchBackend
	if provider, ok := llm.(interface{ ProviderName() string }); ok {
		backend.Provider = provider.ProviderName()
	}
	if availability, ok := llm.(model.WebSearchAvailability); ok {
		backend.UnavailableReason = availability.WebSearchUnavailableReason()
	}
	if searcher, ok := llm.(model.WebSearcher); ok {
		backend.SearchWeb = searcher.SearchWeb
	}
	return backend
}
