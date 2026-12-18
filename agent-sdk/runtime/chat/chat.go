package chat

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/hook"
	"github.com/caelis-labs/caelis/agent-sdk/internal/hookrun"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/google/uuid"
)

// SupportsLoopHooks declares that this factory owns the typed chat phases.
func (Factory) SupportsLoopHooks() {}

// Factory constructs baseline chat agents from one AgentSpec.
type Factory struct {
	SystemPrompt string
}

// Agent is the minimal model-backed chat agent.
type Agent struct {
	validateModelRequest func(context.Context) (func(), error)
	models               map[string]model.LLM
	modelRevision        string
	preparedCalls        map[string]preparedToolCall
	yieldedResults       map[*session.Event]bool
	outputStream         *textStream

	name         string
	model        model.LLM
	tools        []tool.Tool
	toolsByName  map[string]tool.Tool
	systemPrompt string
	reasoning    model.ReasoningConfig
	request      agent.ModelRequestOptions

	resolveModelRequest agent.ModelRequestResolver
	instructions        []model.Part
	admitModelRequest   func(context.Context, agent.ModelRequestAdmission) error
	releaseModelRequest func()

	resolveSessionInstructions agent.SessionInstructionsResolver
	summaryID                  string
}

// New returns one concrete chat agent.
func New(name string, model model.LLM, systemPrompt string) (*Agent, error) {
	if model == nil {
		return nil, errors.New("model is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "chat"
	}
	return &Agent{
		name:         name,
		model:        model,
		toolsByName:  map[string]tool.Tool{},
		systemPrompt: strings.TrimSpace(systemPrompt),
	}, nil
}

// NewWithTools returns one chat agent with builtin tool access.
func NewWithTools(name string, model model.LLM, tools []tool.Tool, systemPrompt string) (*Agent, error) {
	agent, err := New(name, model, systemPrompt)
	if err != nil {
		return nil, err
	}
	agent.tools = append([]tool.Tool(nil), tools...)
	for index, configured := range agent.tools {
		if configured == nil {
			continue
		}
		definition := configured.Definition()
		name := definition.Name
		switch {
		case name == "":
			return nil, fmt.Errorf("tool at index %d has an empty Definition.Name", index)
		case name != strings.TrimSpace(name):
			return nil, fmt.Errorf("tool Definition.Name %q has surrounding whitespace", name)
		case agent.toolsByName[name] != nil:
			return nil, fmt.Errorf("duplicate tool Definition.Name %q", name)
		default:
			agent.toolsByName[name] = configured
		}
	}
	return agent, nil
}

// NewAgent constructs one chat agent from one runtime.AgentSpec.
func (f Factory) NewAgent(_ context.Context, spec agent.AgentSpec) (agent.Agent, error) {
	if spec.ResolveModelRequest != nil {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			name = "chat"
		}
		return &Agent{name: name, models: spec.Models, resolveModelRequest: spec.ResolveModelRequest,
			resolveSessionInstructions: spec.ResolveSessionInstructions}, nil
	}
	systemPrompt := ""
	if raw, ok := spec.Metadata["system_prompt"].(string); ok {
		systemPrompt = strings.TrimSpace(raw)
	}
	if systemPrompt == "" {
		systemPrompt = strings.TrimSpace(f.SystemPrompt)
	}
	if catalog, _ := spec.Metadata[codemode.MetadataCatalog].(string); catalog != "" {
		systemPrompt = codemode.WithCatalog(systemPrompt, catalog)
	}
	chatAgent, err := NewWithTools(spec.Name, spec.Model, spec.Tools, systemPrompt)
	if err != nil {
		return nil, err
	}
	chatAgent.models = spec.Models
	chatAgent.reasoning = reasoningFromMetadata(spec.Metadata)
	chatAgent.request = spec.Request.WithDefaults(agent.ModelRequestOptions{})
	chatAgent.resolveSessionInstructions = spec.ResolveSessionInstructions
	return chatAgent, nil
}

func (a *Agent) Name() string {
	return a.name
}

func (a *Agent) Run(ctx agent.Context) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		// A request snapshot belongs to this Run, never to the shared factory
		// product. Its tools remain fixed until their response has been executed.
		runAgent := *a
		runAgent.yieldedResults = map[*session.Event]bool{}
		a := &runAgent
		defer func() {
			if a.releaseModelRequest != nil {
				a.releaseModelRequest()
			}
		}()
		history, historyErr := messagesFromContextChecked(ctx, hookrun.FromContext(ctx).Evidence.TurnID)
		if historyErr != nil {
			yield(nil, historyErr)
			return
		}
		a.summaryID = ""
		events := ctx.Events()
		if a.resolveSessionInstructions != nil && events.Len() > 0 {
			a.summaryID = promptSummaryID(events.At(0))
		}
		resuming := events.Len() > 0 && compact.IsCompactEvent(events.At(0))
		watchdog := newDefaultGenerationWatchdog()
		visibility := newToolVisibility(a.tools)
		for {
			var dispatchGate func() error
			if resuming {
				reading := true
				_, err := a.drainPendingSubmissions(ctx, &history.live, func(event *session.Event) bool {
					reading = yield(event, nil)
					return reading
				})
				if !reading {
					return
				}
				if err != nil {
					yield(nil, err)
					return
				}
				dispatchGate = resumedInputGate(ctx)
			}
			a.outputStream = nil
			var assistantMessage model.Message
			var calls []model.ToolCall
			var final *model.Response
			var messageID string
			var requestPrefix requestmeta.Snapshot
			ok := true
			var err error
			if early := hookrun.FromContext(ctx).TakeEarly(); early != nil {
				if err = a.refreshModelRequest(ctx); err != nil {
					yield(nil, err)
					return
				}
				evidence := hook.OutputContext{RequestContext: hook.RequestContext{TurnContext: hookrun.FromContext(ctx).Evidence}, OutputSource: early.Source}
				evidence.ConfigurationRevision = a.modelRevision
				a.outputStream, err = newTextStream(ctx, evidence)
				if err != nil {
					yield(nil, err)
					return
				}
				assistantMessage = early.Message
				final = &model.Response{Message: early.Message}
				messageID = uuid.NewString()
			} else {
				assistantMessage, calls, final, messageID, requestPrefix, ok, err = a.collectCanonicalModelStep(ctx, &history, watchdog, &visibility, dispatchGate, func(event *session.Event) bool {
					return yield(event, nil)
				})
				if errors.Is(err, runtimeinput.ErrSteered) {
					watchdog.resetAll()
					continue
				}
				if errors.Is(err, errResumeInputPending) {
					continue
				}
				resuming = false
			}

			if !ok {
				return
			}
			if err != nil {
				var loopErr *GenerationLoopError
				if errors.As(err, &loopErr) {
					if !yield(generationLoopEvent(loopErr), nil) {
						return
					}
				}
				yield(nil, err)
				return
			}
			if len(calls) == 0 {
				candidate, feedback, completeErr := a.completeCandidate(ctx, assistantMessage)
				var reply *session.Event
				if completeErr == nil && feedback == nil && a.publishedReplyComplete(final) {
					reply = modelResponseEvent(assistantMessage, final, messageID, a.model, requestPrefix)
					reply.IntermediateReply = true
				}
				publish := func(e *session.Event) bool {
					ok = yield(e, nil)
					return ok
				}
				accepted, pendingErr := a.drainSubmissions(ctx, ctx.DrainSubmissions(), &history.live, reply, publish)
				if !ok {
					return
				}
				if pendingErr != nil {
					yield(nil, pendingErr)
					return
				}
				if accepted {
					watchdog.resetAll()
					continue
				}
				if completeErr != nil {
					yield(nil, completeErr)
					return
				}
				if feedback != nil {
					if !yield(feedback, nil) {
						return
					}
					hookrun.FromContext(ctx).CommitFeedback(feedback.ID)
					history.live = append(history.live, *feedback.Message)
					continue
				}
				accepted, drainErr := a.drainFinalSubmissions(ctx, &history.live, reply, publish)
				if !ok {
					return
				}
				if drainErr != nil {
					yield(nil, drainErr)
					return
				}
				if accepted {
					watchdog.resetAll()
					continue
				}
				if err := ctx.Err(); err != nil {
					yield(nil, err)
					return
				}
				candidate, err = a.finishOutput(ctx, candidate, history)
				if err != nil {
					yield(nil, err)
					return
				}
				final.Message = candidate
				if !yield(modelResponseEvent(candidate, final, messageID, a.model, requestPrefix), nil) {
					return
				}
				return
			}

			assistantMessage, err = a.finishOutput(ctx, assistantMessage, history)
			if err != nil {
				yield(nil, err)
				return
			}
			if err := a.prepareToolCalls(ctx, calls, &visibility); err != nil {
				yield(nil, err)
				return
			}
			assistantMessage = effectiveAssistantMessage(assistantMessage, calls)
			final.Message = assistantMessage
			toolCallEvents := modelToolCallEvents(assistantMessage, final, messageID, a.model, requestPrefix)
			for _, event := range toolCallEvents {
				a.applyPreparedFact(event)
				if !yield(event, nil) {
					return
				}
			}
			history.live = append(history.live, assistantMessage)
			toolCtx := model.WithProviderRequestMetadata(ctx, model.ProviderRequestMetadata{
				SessionAffinity: ctx.Session().SessionID,
			})
			toolMessages, toolEvents, ok, err := a.executeStepToolCalls(toolCtx, messageID, calls, func(event *session.Event) bool {
				return yield(event, nil)
			}, &visibility)
			if !ok {
				return
			}
			for _, toolEvent := range toolEvents {
				if !a.yieldedResults[toolEvent] && !yield(toolEvent, nil) {
					return
				}
			}
			if err != nil {
				yield(nil, err)
				return
			}
			history.live = append(history.live, toolMessages...)
			accepted, drainErr := a.drainPendingSubmissions(ctx, &history.live, func(event *session.Event) bool {
				ok = yield(event, nil)
				return ok
			})
			if !ok {
				return
			}
			if drainErr != nil {
				yield(nil, drainErr)
				return
			}
			if accepted {
				watchdog.resetAll()
			}
		}
	}
}

func (a *Agent) collectCanonicalModelStep(
	ctx agent.Context,
	history *chatHistory,
	watchdog *generationWatchdog,
	visibility *toolVisibility,
	dispatchGate func() error,
	yield func(*session.Event) bool,
) (model.Message, []model.ToolCall, *model.Response, string, requestmeta.Snapshot, bool, error) {
	invalidAttempts := 0
	for {
		if err := ctx.Err(); err != nil {
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
		}
		if err := a.refreshModelRequest(ctx); err != nil {
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
		}
		*visibility = newToolVisibility(a.tools)
		request := a.modelRequest(history.messages(), *visibility)
		if invalidAttempts > 0 {
			// The rejected envelope never entered Session or tool dispatch.
			// Give this regeneration feedback without replaying malformed input.
			request.Instructions = append(request.Instructions, model.NewTextPart(toolCallRepairInstruction))
		}

		run := hookrun.FromContext(ctx)
		logicalID, assembly := run.RequestAssembly(uuid.NewString)
		requestContext := hook.RequestContext{TurnContext: run.Evidence, ConfigurationRevision: a.modelRevision, LogicalRequestID: logicalID, AssemblyRevision: assembly}
		prepared, cached, prepareErr := a.prepareModel(ctx, hook.PrepareContext{RequestContext: requestContext}, request, history)
		if prepareErr != nil {
			if a.resolveModelRequest != nil && errors.Is(prepareErr, agent.ErrModelRequestSnapshotStale) {
				continue
			}
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, prepareErr
		}
		canonical := request.Messages
		request = prepared
		// A provider must not mutate the canonical history of the next step.
		request.Messages = model.CloneMessages(request.Messages)
		var persistInstructions func(context.Context) error
		if cached == nil {
			var err error
			persistInstructions, err = a.addSessionInstructions(ctx, request)
			if err != nil {
				return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
			}
		}
		bindRequestSource(ctx, request, canonical)
		modelCtx := model.WithProviderRequestMetadata(ctx, model.ProviderRequestMetadata{
			SessionAffinity: ctx.Session().SessionID,
		})
		var receipts []model.Invocation
		modelCtx = model.WithInvocationObserver(modelCtx, func(in model.Invocation) { receipts = append(receipts, in) })
		if admit := a.admitModelRequest; admit != nil {
			modelCtx = model.WithInvocationAdmission(modelCtx, func(ctx context.Context, _ *model.Request) error {
				return admit(ctx, agent.ModelRequestAdmission{RequestID: uuid.NewString()})
			})
		}
		if persistInstructions != nil {
			var once sync.Once
			var persistErr error
			modelCtx = model.WithInvocationStart(modelCtx, func(ctx context.Context, _ model.Invocation, _ *model.Request) error {
				once.Do(func() { persistErr = persistInstructions(ctx) })
				return persistErr
			})
		}
		modelCtx = modelHookContext(modelCtx, requestContext)
		evidence := hook.OutputContext{RequestContext: requestContext}
		final := cached
		var messageID string
		var err error
		gate, _ := ctx.(runtimeinput.GenerationGate)
		var published publishedAttempt
		if final == nil {
			evidence.OutputSource = hook.OutputProvider
			var collected collectedResponse
			collected, err = generateForeground(modelCtx, gate, dispatchGate, a.model, request, watchdog, func(event *session.Event) bool {
				published.observe(event)
				return yield(event)
			})
			final, a.outputStream, messageID = collected.response, collected.stream, collected.messageID
		} else {
			if dispatchGate != nil {
				if err := dispatchGate(); err != nil {
					return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
				}
			}
			evidence.OutputSource = hook.OutputCache
			a.outputStream, err = newTextStream(ctx, evidence)
			messageID = uuid.NewString()
		}
		for _, receipt := range receipts {
			if yield != nil && !yield(session.NewModelInvocationReceipt(receipt, "chat")) {
				return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, false, nil
			}
		}
		if errors.Is(err, runtimeinput.ErrSteered) {
			run.FinishRequest(logicalID)
			err = a.applySteer(ctx, history, &published, request, receipts, yield)
		}
		if err != nil {
			if a.resolveModelRequest != nil && errors.Is(err, agent.ErrModelRequestSnapshotStale) {
				watchdog.resetAll()
				continue
			}
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
		}
		resultEvidence := evidence
		resultEvidence.InvocationID = final.InvocationID
		resultEvidence.AttemptOrdinal = uint64(len(receipts))
		final, err = resultModel(ctx, resultEvidence, final)
		if err != nil {
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
		}
		if !run.Hooks.StreamMode.PublishesIncrementally() {
			final.Message = normalizeAssistantCitations(final.Message, canonical)
		}

		assistantMessage, calls, err := validateAssistantToolCalls(final.Message)
		if err == nil {
			run.FinishRequest(logicalID)
			prefix := requestmeta.ForRequest(request)
			if cached == nil {
				prefix.Source = request.Source
			}
			if len(calls) > 0 && gate != nil {
				if err := gate.ReleaseToolBatch(); err != nil {
					if errors.Is(err, runtimeinput.ErrSteered) {
						err = a.applySteer(ctx, history, &published, request, receipts, yield)
					}
					return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
				}
			}
			return assistantMessage, calls, final, messageID, prefix, true, nil
		}
		if invalidAttempts >= maxInvalidToolCallRepairAttempts {
			return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, true, err
		}
		invalidAttempts++
		run.FinishRequest(logicalID)
		if reset := invalidToolCallAttemptResetEvent(invalidAttempts, messageID); reset != nil {
			if yield != nil && !yield(reset) {
				return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, false, nil
			}
		}
		for _, event := range invalidToolCallWarningEvents(final.Message, err, !request.Stream) {
			if yield != nil && !yield(event) {
				return model.Message{}, nil, nil, "", requestmeta.Snapshot{}, false, nil
			}
		}
	}
}

// Metadata returns one stable agent metadata map for upstream assembly.
func Metadata(systemPrompt string) map[string]any {
	systemPrompt = strings.TrimSpace(systemPrompt)
	if systemPrompt == "" {
		return nil
	}
	return map[string]any{"system_prompt": systemPrompt}
}
