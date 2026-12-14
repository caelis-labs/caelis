package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/hookrun"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	tasktool "github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

type toolFactTarget struct {
	definition tool.Definition
	source     tool.Tool
}

// appendToolFact commits actual Host calls and their complete outcome once.
func (r *Runtime) appendToolFact(ctx context.Context, ref session.SessionRef, turnID string, call tool.Call, result *tool.Result, callErr error, targets ...toolFactTarget) (*session.Event, error) {
	var input map[string]any
	decoder := json.NewDecoder(bytes.NewReader(call.Input))
	decoder.UseNumber()
	if err := decoder.Decode(&input); err != nil {
		return nil, err
	}
	kind := session.EventTypeToolCall
	status := "pending"
	if result != nil {
		kind = session.EventTypeToolResult
		status = "completed"
		if callErr != nil {
			status = "failed"
		}
	}
	execution := tool.InvocationFromContext(ctx)
	event := &session.Event{Type: kind, Visibility: session.VisibilityMirror,
		ID:    fmt.Sprintf("tool:%s:%s:%s", execution.TurnID, execution.ItemID, kind),
		Scope: &session.EventScope{TurnID: turnID, Source: "runtime_tool"}, Actor: session.ActorRef{Kind: session.ActorKindTool, ID: call.ID, Name: call.Name},
		Tool: runtimeToolFact(ctx, call, status, input)}
	event.IdempotencyKey = event.ID
	var processingErr error
	if result != nil {
		full, err := tool.CloneResult(*result, nil)
		if err != nil {
			return nil, err
		}
		event.Tool.Result = &full
		effectErr := hookrun.EffectError(callErr)
		event.Tool.Outcome = session.ToolOutcome(codeModeOutcome(effectErr))
		observation := toolbinding.Observed(ctx)
		if event.Tool.Outcome == session.ToolOutcomeSucceeded {
			event.Tool.Status = "completed"
		}
		def := tool.Definition{Name: call.Name}
		var source tool.Tool
		if len(targets) > 0 {
			def = tool.CloneDefinition(targets[0].definition)
			source = targets[0].source
		}
		event.Tool.Discovery = observation.Discovery && effectErr == nil
		projection := hookrun.FromContext(ctx).Hooks.ToolProjection
		message, _, viewErr := toolbinding.ProjectResult(ctx, def, call, full, callErr, projection.Preview)
		processingErr = viewErr
		if viewErr != nil {
			observation.BuiltinDisplay = nil
		}
		event.Message = &message
		if ownsNestedCommandPresentation(ctx, call, source) {
			toolbinding.ApplyResultPresentation(event, full, callErr, "", observation.EventMeta(), toolbinding.TaskResultSourceMeta(true))
		} else if isCodeModeChild(ctx) && call.Name == tasktool.ToolName && toolbinding.IsTaskResultSource(source) && observation.TaskEvent != nil {
			// Preserve the producer identity for nested Task observations
			// without changing the script's reply or command presentation.
			event.Meta = toolbinding.MergeEventMeta(observation.EventMeta(), toolbinding.TaskResultSourceMeta(true))
		} else if callErr == nil && processingErr == nil && isCodeModeChild(ctx) && len(observation.BuiltinDisplay) > 0 {
			toolbinding.ApplyResultPresentation(event, full, nil, "", observation.EventMeta(), toolbinding.TaskResultSourceMeta(false))
		}
		event.Tool.ErrorCode = string(errorcode.CodeOf(callErr))
		// Never include a tool's pre-transform diagnostic in a view failure.
		event.Tool.ProcessingFailure = hookrun.ProcessingFailure(callErr)
		if processingErr != nil && event.Tool.ProcessingFailure == nil {
			event.Tool.ProcessingFailure = hookrun.ProcessingFailure(&hookrun.ProcessingError{Cause: processingErr, EffectError: effectErr})
		}
		event.Tool.Error = errorText(callErr)
		if message := tool.FailedReplyMessage(callErr); message != "" && errorcode.CodeOf(callErr) == errorcode.Unknown && isCodeModeChild(ctx) {
			event.Tool.Error = codeModeReplyDiagnostic(ctx, full, message)
		}
	}
	// Resolve a nested binding under the live admission context. Work waiting
	// for the writer or a cold index must not consume the receipt budget.
	if result == nil && isCodeModeChild(ctx) && toolbinding.Target(ctx) != nil {
		release, err := r.acquireSessionWrite(ctx, ref)
		if err != nil {
			return nil, err
		}
		defer release()
		history, err := session.ReadDispatchHistory(ctx, r.sessions, ref)
		if err != nil {
			return nil, err
		}
		if err := validateRecordedCodeModeBinding(ctx, history, call); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	req := session.AppendEventRequest{SessionRef: ref, MutationGuard: session.RuntimeMutationGuard(ctx), Event: event}
	if result != nil && call.Name == mcp.SearchToolName {
		wait, stop := toolbinding.ResultSettlementContext(ctx)
		release, err := r.acquireSessionWrite(wait, ref)
		stop()
		if err != nil {
			return nil, err
		}
		defer release()
	}
	persisted, err := r.appendToolRecord(ctx, req)
	if err != nil {
		return nil, err
	}
	if sink, ok := ctx.Value(nestedToolEventSinkKey{}).(func(*session.Event)); ok {
		sink(persisted)
	}
	return persisted, processingErr
}

func runtimeToolFact(ctx context.Context, call tool.Call, status string, input map[string]any) *session.EventTool {
	execution := tool.InvocationFromContext(ctx)
	fact := &session.EventTool{ID: call.ID, Name: call.Name, Status: status, Input: input, Execution: execution, Binding: toolbinding.Target(ctx)}
	if parent := tool.ParentFromContext(ctx); parent != nil {
		parentExecution := execution
		parentExecution.ItemID = parent.ItemID
		fact.Parent = &session.EventParentTool{Kind: parent.Kind, CallID: parent.ID, Name: parent.Name, Execution: parentExecution}
	}
	return fact
}

func ownsNestedCommandPresentation(ctx context.Context, call tool.Call, target tool.Tool) bool {
	return isCodeModeChild(ctx) && call.Name == shell.RunCommandToolName && toolbinding.IsTaskResultSource(target)
}

type nestedCommandObserver struct {
	publish func(*session.Event)
	fact    *session.EventTool
	target  tool.Tool
}

func (o nestedCommandObserver) ObserveToolResult(progress toolbinding.Progress) {
	fact := *o.fact
	event := &session.Event{
		Type: session.EventTypeToolResult, Visibility: session.VisibilityUIOnly,
		Scope: &session.EventScope{TurnID: fact.Execution.TurnID, Source: "runtime_tool"},
		Actor: session.ActorRef{Kind: session.ActorKindTool, ID: fact.ID, Name: fact.Name},
		Tool:  &fact,
	}
	toolbinding.ApplyResultPresentation(event, progress.Result, nil, "", progress.EventMeta, toolbinding.TaskResultSourceMeta(toolbinding.IsTaskResultSource(o.target)))
	o.publish(event)
}
