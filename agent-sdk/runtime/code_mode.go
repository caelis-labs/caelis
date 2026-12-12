package runtime

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/hookrun"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/toolbinding"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

type codeModeAdmissionKey struct{}
type nestedToolEventSinkKey struct{}

var errCodeModeHostClosed = errors.New("code mode host admission is closed")

type runtimeCodeModeTool struct {
	producingModel model.LLM
	runtime        *Runtime
	execution      *codeModeExecution
	declaration    *codemode.Tool
	tasks          *taskRuntime
	active         session.Session
	sessions       session.Reader
	ref            session.SessionRef
	availableTools func() []tool.Tool
	lookup         func(context.Context, string) (tool.Tool, bool, error)
	checkBinding   func(context.Context, tool.Binding) error
	validate       func(context.Context) (func(), error)
}

func (t runtimeCodeModeTool) Definition() tool.Definition { return t.declaration.Definition() }

func (runtimeCodeModeTool) RuntimeNativeSchedule(toolbinding.Token, context.Context, tool.Call) toolbinding.NativeSchedule {
	return toolbinding.NativeSchedule{Ordered: true}
}

func (t runtimeCodeModeTool) RuntimeCall(_ toolbinding.Token, ctx context.Context, call tool.Call, dispatch toolbinding.Dispatch) (tool.Result, error) {
	t.producingModel = dispatch.Model
	return t.Call(ctx, call)
}

func (t runtimeCodeModeTool) Call(ctx context.Context, call tool.Call) (tool.Result, error) {
	limits, err := t.declaration.EffectiveLimits()
	if err != nil {
		return tool.Result{}, err
	}
	if t.declaration.Executor == nil {
		return tool.Result{}, fmt.Errorf("code mode executor is unavailable")
	}
	var input struct {
		Reset *bool           `json:"reset"`
		Code  json.RawMessage `json:"code"`
		File  json.RawMessage `json:"file"`
	}
	if err := json.Unmarshal(call.Input, &input); err != nil {
		return tool.Result{}, err
	}
	if input.Reset != nil {
		if !*input.Reset || len(input.Code) != 0 || len(input.File) != 0 {
			return tool.Result{}, tool.NewError(tool.ErrorCodeInvalidInput, "reset:true is mutually exclusive with code and file")
		}
		if t.runtime == nil {
			return tool.Result{}, fmt.Errorf("js_exec reset requires Runtime Session binding")
		}
		toolbinding.Observed(ctx).ScriptCompletion = "completed"
		return t.runtime.resetCodeMode(t.ref, t.declaration.Executor), nil
	}
	source, err := t.declaration.ReadSource(call, limits.SourceBytes)
	if err != nil {
		return tool.Result{}, tool.WrapError(tool.ErrorCodeInvalidInput, err, "js_exec source: "+err.Error())
	}
	if t.runtime != nil {
		ctx, t.execution, err = t.runtime.acquireCodeMode(ctx, t.ref, t.declaration.Executor)
		if err != nil {
			return tool.Result{}, err
		}
	}
	if t.tasks != nil && t.declaration.Name == codemode.ToolName {
		return t.tasks.startCodeMode(ctx, t, call, source, limits)
	}
	defer t.execution.release()
	return t.execute(ctx, call, source, limits)
}

func (t runtimeCodeModeTool) execute(ctx context.Context, call tool.Call, source codemode.Source, limits codemode.Limits) (tool.Result, error) {
	events, err := t.sessions.Events(ctx, session.EventsRequest{SessionRef: t.ref, IncludeTransient: true})
	if err != nil {
		return tool.Result{}, err
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	host := &codeModeHost{ctx: workCtx, receiptCtx: ctx, cancel: cancel, owner: t, parent: call, limits: limits,
		targets: map[string]codeModeTarget{}, codeModeResults: newCodeModeResults(), drained: make(chan struct{})}
	executor := t.declaration.Executor
	if t.execution != nil {
		host.origins = t.execution.environment.origins
		executor = t.execution.environment.engine
	}
	if err := host.prepareTargets(ctx, events); err != nil {
		return tool.Result{}, err
	}
	type execution struct {
		output codemode.Output
		err    error
	}
	done := make(chan execution, 1)
	go func() {
		output, err := executor.Execute(workCtx, source, limits, host)
		done <- execution{output: output, err: err}
	}()
	var completed execution
	select {
	case completed = <-done:
	case <-ctx.Done():
		host.stop()
		completed = <-done
	}
	if t.execution != nil && (ctx.Err() != nil || (completed.err != nil && errorcode.CodeOf(completed.err) != codemode.ErrorCodeJavaScript)) {
		t.execution.retire = true
	}
	// An executor cannot retain Host and dispatch after returning.
	host.stop()
	// Foreground cancellation may stop waiting, but Runner completion must retain
	// the existing Run owner until the adapter and every Host producer have exited.
	<-host.drained
	host.mu.Lock()
	defer host.mu.Unlock()
	if completed.err == nil && !validCodeModeOutput(completed.output, limits.OutputBytes) {
		completed.err = errors.Join(completed.err, fmt.Errorf("code mode output must be bounded JSON"))
	}
	var result tool.Result
	observation := toolbinding.Observed(ctx)
	observation.Source = &source

	if completed.err == nil {
		result.Content, completed.err = host.returnedParts(completed.output)
	}
	unknown := false
	for _, failure := range host.failures {
		if failure.Outcome == codemode.OutcomeUnknown {
			unknown = true
			break
		}
	}
	observation.ScriptCompletion = "completed"
	if completed.err != nil || host.fatal != nil || unknown {
		publicErr := completed.err
		if completed.err != nil || host.fatal != nil {
			observation.ScriptCompletion = "failed"
		}
		if host.fatal != nil && !errorcode.Is(completed.err, codemode.ErrorCodeJavaScript) {
			publicErr = codemode.PublicHostError(call.Name, host.fatal)
		}
		if publicErr == nil {
			publicErr = codemode.PublicHostError(call.Name, errorcode.New(errorcode.UnknownOutcome, "tool outcome is unknown"))
		}
		diagnostic := tool.ErrorPayload(publicErr)
		code, _ := diagnostic["error_code"].(string)
		if unknown {
			// The uncertain child determines settlement, while the diagnostic
			// describes what stopped the script.
			code = string(errorcode.UnknownOutcome)
			diagnostic["error_code"] = code
		}
		if len(host.failures) != 0 {
			for key, value := range host.failurePayload(observation.ScriptCompletion == "failed") {
				diagnostic[key] = value
			}
		}
		appendCodeModePayload(&result, diagnostic)
		return result, &codemode.ExecutionError{Message: publicErr.Error(), Code: tool.ErrorCode(code), Err: errors.Join(host.fatal, completed.err)}
	}
	return result, nil
}

// Keep a script’s standalone JSON unchanged; diagnostics add an envelope only
// when there is additional classification to report.
func appendCodeModePayload(result *tool.Result, payload map[string]any) {
	for i, block := range result.Content {
		if structured, ok := block.(tool.StructuredContent); ok {
			payload["result"] = structured.Value
			raw, _ := json.Marshal(payload)
			result.Content[i] = tool.StructuredContent{Value: raw}
			return
		}
	}
	raw, _ := json.Marshal(payload)
	result.Content = append(result.Content, tool.StructuredContent{Value: raw})
}

type codeModeTarget struct {
	tool       tool.Tool
	definition tool.Definition
	digest     [32]byte
}

func codeModeDefinitionDigest(def tool.Definition) [32]byte {
	raw, _ := json.Marshal(def)
	return sha256.Sum256(raw)
}

type codeModeHost struct {
	origins      cipher.AEAD
	failureBytes int
	receiptCtx   context.Context
	ctx          context.Context
	cancel       context.CancelFunc
	owner        runtimeCodeModeTool
	parent       tool.Call
	limits       codemode.Limits
	targets      map[string]codeModeTarget
	bindings     map[string]tool.Binding
	failures     []codeModeFailure
	mu           sync.Mutex
	closed       bool
	drained      chan struct{}
	drainClosed  bool
	pending      int
	calls        int

	fatal error
	*codeModeResults
}

func (h *codeModeHost) ExecutionState() codemode.ExecutionState {
	if h.owner.execution != nil {
		return h.owner.execution.state
	}
	return codemode.ExecutionState{}
}

func (h *codeModeHost) stop() {
	h.mu.Lock()
	h.closed = true
	h.cancel()
	h.closeDrainLocked()
	h.mu.Unlock()
}

func (h *codeModeHost) closeDrainLocked() {
	if h.closed && h.pending == 0 && !h.drainClosed {
		close(h.drained)
		h.drainClosed = true
	}
}

// admit checks whether this script can dispatch or hand off a child call.
// Lock order is snapshot guard, then host.mu; no approval wait holds either.
func (h *codeModeHost) admit(ctx context.Context, validateTarget func(context.Context) (func(), error)) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, validationErr := validateTarget(ctx)
	h.mu.Lock()
	switch {
	case h.closed:
		validationErr = errCodeModeHostClosed
	case h.ctx.Err() != nil:
		validationErr = h.ctx.Err()
	case ctx.Err() != nil:
		validationErr = ctx.Err()
	}
	if validationErr != nil {
		h.mu.Unlock()
		if release != nil {
			release()
		}
		return nil, validationErr
	}
	return func() { h.mu.Unlock(); release() }, nil
}

func (h *codeModeHost) Call(ctx context.Context, name string, args json.RawMessage) (codemode.Reply, error) {
	return h.call(ctx, name, args, false, false)
}

func (h *codeModeHost) CallJSON(ctx context.Context, name string, args json.RawMessage) (codemode.Reply, error) {
	return h.call(ctx, name, args, false, true)
}

func (h *codeModeHost) call(requestCtx context.Context, name string, arguments json.RawMessage, discovery, jsonOutput bool) (returned codemode.Reply, callError error) {
	admitted := false
	defer func() {
		callError = withMCPDiscoveryEntryHint(callError, "tools.search({name})")
		h.mu.Lock()
		defer h.mu.Unlock()
		h.recordFailureLocked(requestCtx, name, returned, callError)
		if admitted {
			h.pending--
			h.closeDrainLocked()
		}
	}()

	if err := requestCtx.Err(); err != nil {
		return codemode.Reply{}, err
	}
	h.mu.Lock()
	if h.closed || h.ctx.Err() != nil {
		h.mu.Unlock()
		return codemode.Reply{}, fmt.Errorf("code mode host admission is closed")
	}
	if h.calls >= h.limits.Calls {
		h.mu.Unlock()
		return codemode.Reply{}, tool.NewError(errorcode.ResourceExhausted, "code mode call budget exceeded")
	}
	// Count requests, including rejected names and malformed arguments, before
	// schema compilation or other potentially expensive host work.
	h.calls++
	ordinal := h.calls
	h.pending++
	admitted = true
	h.mu.Unlock()
	if raw := bytes.TrimSpace(arguments); len(raw) == 0 || raw[0] != '{' {
		return codemode.Reply{}, tool.NewError(tool.ErrorCodeInvalidInput, "host arguments must be a JSON object")
	}
	target, err := h.resolveTarget(requestCtx, name, discovery)
	if err != nil {
		return codemode.Reply{}, err
	}
	var jsonOutputKey string
	if jsonOutput {
		if declaration := h.owner.declaration; mcp.IsDefinition(target.definition) && declaration != nil && declaration.JSONOutputMetadataKey != nil {
			jsonOutputKey = declaration.JSONOutputMetadataKey(tool.CloneDefinition(target.definition))
		}
		if jsonOutputKey == "" {
			return codemode.Reply{}, tool.NewError(tool.ErrorCodeInvalidInput, "explicit JSON output is unavailable for this tool")
		}
	}

	h.mu.Lock()
	if h.closed || h.ctx.Err() != nil {
		h.mu.Unlock()
		return codemode.Reply{}, fmt.Errorf("code mode host admission is closed")
	}
	parentExecution := tool.InvocationFromContext(h.ctx)
	callID := fmt.Sprintf("%s/%s/host-%d", parentExecution.TurnID, parentExecution.ItemID, ordinal)
	h.mu.Unlock()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	if jsonOutputKey != "" {
		ctx = mcp.WithJSONOutput(ctx, jsonOutputKey)
	}
	stop := context.AfterFunc(requestCtx, cancel)
	defer stop()
	validateTarget := h.owner.targetAdmission(name, target)
	admission := func(ctx context.Context) (func(), error) { return h.admit(ctx, validateTarget) }
	// This eligibility check is advisory; final dispatch repeats it after approval
	// and retains the guard through its final dispatch admission.
	release, err := admission(ctx)
	if err != nil {
		return codemode.Reply{}, err
	}
	release()
	call := tool.Call{ID: callID, Name: name, Input: append(json.RawMessage(nil), arguments...)}
	parent := tool.ParentCall{Kind: codemode.ToolKind, ID: h.parent.ID, Name: h.parent.Name, ItemID: parentExecution.ItemID}
	ctx = context.WithValue(ctx, codeModeAdmissionKey{}, &codeModeAdmissionBinding{
		callID: call.ID, name: call.Name, parent: parent, validate: admission, validateTarget: validateTarget,
	})
	var targetBinding *tool.Binding
	if mcp.IsDefinition(target.definition) {
		binding := mcp.BindingForDefinition(target.definition)
		targetBinding = &binding
	}
	ctx = toolbinding.WithOccurrence(ctx, toolbinding.Allocate(target.tool, call), &parent, targetBinding)
	call, synthetic, prepareErr := toolbinding.PrepareArguments(ctx, target.tool, call)
	if prepareErr != nil && synthetic == nil {
		return codemode.Reply{}, codeModeHostError(prepareErr)
	}
	ctx = toolbinding.WithPrepared(ctx, call, synthetic, prepareErr)
	if _, err := h.appendToolFact(ctx, call, nil, nil, target); err != nil {
		h.fail(err)
		return codemode.Reply{}, err
	}
	ctx, _ = toolbinding.Observe(ctx)
	var report func(toolbinding.Progress)
	if publish, ok := ctx.Value(nestedToolEventSinkKey{}).(func(*session.Event)); ok && ownsNestedCommandPresentation(ctx, call, target.tool) {
		report = (nestedCommandObserver{publish: publish, fact: runtimeToolFact(ctx, call, "", nil), target: target.tool}).ObserveToolResult
	}
	callCtx, stopProgress := context.WithCancel(toolbinding.WithProgress(ctx, report))
	defer stopProgress()
	result, callErr := toolbinding.Call(callCtx, target.tool, call, toolbinding.Dispatch{Model: h.owner.producingModel})
	stopProgress()
	callErr = codeModeHostError(callErr)
	outcome := codeModeOutcome(callErr)
	settle, stopSettlement := toolbinding.ResultSettlementContext(ctx)
	referenced, persistErr := toolbinding.StageResultAttachments(settle, result)
	stopSettlement()
	var receipt *session.Event
	if persistErr == nil {
		receipt, persistErr = h.appendToolFact(ctx, call, &referenced, callErr, target)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if persistErr != nil {
		persistErr = codeModeHostError(persistErr)
		h.failLocked(persistErr)
		return codemode.Reply{CallID: callID, IsError: true, Outcome: outcome}, errors.Join(callErr, persistErr)
	}
	if callErr == nil {
		return h.project(callID, referenced, outcome, target.definition, receipt)
	}
	// A settled failure leaves admission open. An explicitly supplied receipt
	// for an uncertain effect is still observable, with unknown settlement.
	if h.ctx.Err() == nil && requestCtx.Err() == nil && (codemode.IsRecoverableCallError(callErr) ||
		outcome == codemode.OutcomeUnknown && errorcode.Is(callErr, errorcode.UnknownOutcome) && tool.HasFailedReply(callErr)) {
		reply, projectErr := h.project(callID, referenced, outcome, target.definition, receipt)
		if projectErr == nil {
			if tool.HasFailedReply(callErr) && errorcode.CodeOf(callErr) == errorcode.Unknown {
				message := receipt.Tool.Error
				reply.FailureMessage = message[:min(len(message), 512)]
				return reply, nil
			}
			return reply, callErr
		}
		if errorcode.Is(projectErr, errorcode.ResourceExhausted) {
			return reply, errors.Join(callErr, projectErr)
		}
		callErr = errors.Join(callErr, projectErr)
	}
	if h.ctx.Err() == nil && requestCtx.Err() == nil {
		var refusal *policy.RefusalError
		if errors.As(callErr, &refusal) {
			h.failLocked(codemode.NewPublicPermissionError(refusal.Error()))
		} else {
			h.failLocked(callErr)
		}
	}
	return codemode.Reply{CallID: callID, IsError: true, Outcome: outcome}, callErr
}

func codeModeOutcome(err error) string {
	err = hookrun.EffectError(err)
	var completed *completedCommandError
	if errors.As(err, &completed) {
		return codemode.OutcomeSucceeded
	}
	if errorcode.Is(err, errorcode.UnknownOutcome) || errorcode.Is(err, errorcode.Cancelled) || errors.Is(err, context.Canceled) {
		return codemode.OutcomeUnknown
	}
	if err != nil {
		return codemode.OutcomeFailed
	}
	return codemode.OutcomeSucceeded
}

func (h *codeModeHost) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failLocked(err)
}

func (h *codeModeHost) failLocked(err error) {
	if h.fatal == nil {
		h.fatal = err
	}
	h.closed = true
	h.cancel()
	h.closeDrainLocked()
}

func (h *codeModeHost) appendToolFact(ctx context.Context, call tool.Call, result *tool.Result, callErr error, target codeModeTarget) (*session.Event, error) {
	r := h.owner.runtime
	turnID := tool.InvocationFromContext(h.ctx).TurnID
	receipt, err := r.appendToolFact(ctx, h.owner.ref, turnID, call, result, callErr, toolFactTarget{definition: target.definition, source: target.tool})
	if err != nil || callErr != nil || result == nil {
		return receipt, err
	}
	update := toolbinding.Observed(ctx).PlanUpdate
	if update == nil {
		return receipt, nil
	}
	// Plan state follows the trusted dispatch observation and its durable
	// receipt, even if the script later returns a different JSON value.
	settle, cancel := toolbinding.ResultSettlementContext(ctx)
	defer cancel()
	event, err := r.commitPlan(settle, h.owner.ref, turnID, defaultControllerRef(h.owner.active), receipt.IdempotencyKey, *update)
	if err != nil {
		return receipt, err
	}
	if publish, ok := ctx.Value(nestedToolEventSinkKey{}).(func(*session.Event)); ok {
		publish(event)
	}
	return receipt, nil
}
