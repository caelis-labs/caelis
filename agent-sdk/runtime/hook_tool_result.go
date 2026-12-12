package runtime

import (
	"context"
	"errors"
	"reflect"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/internal/hookrun"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

type resultHookTool struct {
	base     tool.Tool
	concrete tool.Tool
}

func (t resultHookTool) RuntimeMediaRequirement(toolbinding.Token) model.Capability {
	return toolbinding.MediaRequirement(t.concrete)
}
func (t resultHookTool) RuntimeNativeSchedule(_ toolbinding.Token, ctx context.Context, call tool.Call) toolbinding.NativeSchedule {
	return toolbinding.ScheduleNativeCall(ctx, t.concrete, call)
}

func (t resultHookTool) Definition() tool.Definition {
	return tool.CloneDefinition(t.base.Definition())
}
func (t resultHookTool) RuntimeTaskResultSource(toolbinding.Token) bool {
	return toolbinding.IsTaskResultSource(t.base)
}
func (t resultHookTool) RuntimePrepareInvocation(_ toolbinding.Token, c tool.Call) tool.InvocationContext {
	return toolbinding.Allocate(t.base, c)
}
func (t resultHookTool) Call(ctx context.Context, c tool.Call) (tool.Result, error) {
	return t.RuntimeCall(toolbinding.Token{}, ctx, c, toolbinding.Dispatch{})
}

func (t resultHookTool) RuntimeCall(_ toolbinding.Token, ctx context.Context, c tool.Call, dispatch toolbinding.Dispatch) (tool.Result, error) {
	var r tool.Result
	e := hookrun.FromContext(ctx).Evidence
	err := agent.TraceLifecycle(ctx, agent.LifecycleEvent{Operation: agent.LifecycleTool, SessionRef: e.SessionRef, RunID: e.RunID, TurnID: e.TurnID, StepID: c.ID, Name: c.Name}, hookrun.FromContext(ctx).Trace, func(ctx context.Context) error {
		var err error
		r, err = toolbinding.Call(ctx, t.base, c, dispatch)
		return err
	})
	original := r
	r, err = hookrun.FullResult(ctx, t.Definition(), c, r, err)
	observation := toolbinding.Observed(ctx)
	var processing *hookrun.ProcessingError
	if errors.As(err, &processing) {
		// A failed transform may have been redacting the display as well as the reply.
		*observation = toolbinding.Observation{}
	} else if (observation.BuiltinDisplay != nil || observation.PlanUpdate != nil) && !reflect.DeepEqual(original.Content, r.Content) {
		// The original observations may contain data removed by the Result hook.
		observation.BuiltinDisplay = nil
		observation.PlanUpdate = nil
	}
	return r, err
}
