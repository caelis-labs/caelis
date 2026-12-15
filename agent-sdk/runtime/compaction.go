package runtime

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// CompactionConfig controls codex-style checkpoint compaction.
type CompactionConfig struct {
	// Async opts into turn-scoped speculative compaction. The zero value is off.
	Async AsyncCompactionConfig
	// Idle opts into Host-coordinated compaction after successful Turn completion.
	Idle                        IdleCompactionConfig
	Enabled                     bool
	WatermarkRatio              float64
	ForceWatermarkRatio         float64
	DefaultContextWindowTokens  int
	ReserveOutputTokens         int
	SafetyMarginTokens          int
	EstimatedPromptPrefixTokens int
}

func normalizeCompactionConfig(cfg CompactionConfig) CompactionConfig {
	if cfg.DefaultContextWindowTokens <= 0 {
		cfg.DefaultContextWindowTokens = 200000
	}
	if cfg.EstimatedPromptPrefixTokens < 0 {
		cfg.EstimatedPromptPrefixTokens = 0
	}
	return cfg
}

type codexStyleCompactor struct {
	cfg CompactionConfig
}

func newCodexStyleCompactor(cfg CompactionConfig) compact.Engine {
	return &codexStyleCompactor{cfg: normalizeCompactionConfig(cfg)}
}

func (c *codexStyleCompactor) planPreparation(req compact.Request) (compact.Result, compact.TriggerDecision) {
	promptEvents := compact.PromptEventsFromLatestCompact(req.Events)
	usagePromptEvents := promptEventsWithPending(promptEvents, req.PendingEvents)
	result := compact.Result{
		PromptEvents: promptEvents,
		Usage:        c.snapshotUsage(req, usagePromptEvents),
	}
	if !c.cfg.Enabled || req.Model == nil {
		return result, compact.TriggerDecision{}
	}
	return result, c.decide(result.Usage, req)
}

func (c *codexStyleCompactor) Prepare(ctx context.Context, req compact.Request) (compact.Result, error) {
	result, decision := c.planPreparation(req)
	if !decision.ShouldCompact {
		return result, nil
	}
	compacted, err := c.compact(ctx, req, decision.Reason, false)
	if err != nil {
		return result, err
	}
	return compacted, nil
}

func (c *codexStyleCompactor) Force(ctx context.Context, req compact.Request, trigger string) (compact.Result, error) {
	if err := req.ValidateCoverage(); err != nil {
		return compact.Result{}, err
	}
	promptEvents := compact.PromptEventsFromLatestCompact(req.Events)
	result := compact.Result{
		PromptEvents: promptEvents,
		Usage:        c.snapshotUsage(req, promptEventsWithPending(promptEvents, req.PendingEvents)),
	}
	if len(compact.EventsAfterLatestCompact(req.Events)) == 0 {
		return result, nil
	}
	if req.Model == nil {
		return compact.Result{}, errors.New("agent-sdk/runtime: compact model is required")
	}
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		trigger = "manual"
	}
	return c.compact(ctx, req, trigger, false)
}

func (c *codexStyleCompactor) CompactOnOverflow(ctx context.Context, req compact.Request, cause error) (compact.Result, error) {
	if !c.cfg.Enabled || req.Model == nil {
		promptEvents := compact.PromptEventsFromLatestCompact(req.Events)
		return compact.Result{
			PromptEvents: promptEvents,
			Usage:        c.snapshotUsage(req, promptEventsWithPending(promptEvents, req.PendingEvents)),
		}, cause
	}
	if !model.IsContextOverflow(cause) {
		return compact.Result{}, cause
	}
	return c.compact(ctx, req, "overflow_recovery", true)
}

func (c *codexStyleCompactor) decide(usage compact.UsageSnapshot, req compact.Request) compact.TriggerDecision {
	if usage.EffectiveInputBudget <= 0 || req.Model == nil {
		return compact.TriggerDecision{}
	}
	if len(compact.EventsAfterLatestCompact(req.Events)) == 0 {
		return compact.TriggerDecision{}
	}
	return evaluateWatermark(usage, c.cfg)
}

func (c *codexStyleCompactor) compact(ctx context.Context, req compact.Request, trigger string, recovering bool) (compact.Result, error) {
	if err := req.ValidateCoverage(); err != nil {
		return compact.Result{}, err
	}
	_, baseData, _ := compact.LatestCompactEvent(req.Events)
	delta := compact.EventsAfterLatestCompact(req.Events)
	if len(delta) == 0 {
		if recovering {
			return compact.Result{}, noCompactionPrefix("no uncovered history before the current input")
		}
		promptEvents := compact.PromptEventsFromLatestCompact(req.Events)
		return compact.Result{
			PromptEvents: promptEvents,
			Usage:        c.snapshotUsage(req, promptEventsWithPending(promptEvents, req.PendingEvents)),
		}, nil
	}

	if req.InContextRequest == nil && req.Assemble != nil {
		frozen, err := req.Assemble()
		if err != nil {
			return compact.Result{}, err
		}
		req.InContextRequest = frozen
	}
	if req.InContextRequest == nil {
		return compact.Result{}, errors.New("agent-sdk/runtime: assembled model context is required for compaction")
	}
	ctx = runtimeinput.WithManagedProvenance(ctx)
	source := req
	partial := recovering
	if req.Coverage == nil && !partial {
		cuts, err := compactionCuts(delta)
		if err != nil {
			return compact.Result{}, err
		}
		partial = len(cuts) == 0 || cuts[len(cuts)-1] < len(delta)
	}
	var compactText string
	var previousPrefix []model.Message
	if req.Session.SessionID != "" {
		ctx = model.WithProviderRequestMetadata(ctx, model.ProviderRequestMetadata{SessionAffinity: req.Session.SessionID})
	}
	prompt := syncCompactionPrompt
	if req.Coverage != nil {
		prompt = backgroundCompactionPrompt
	}
	limit := 0
	for attempt := 0; ; attempt++ {
		if req.Coverage == nil && (partial || limit > 0) {
			var err error
			source, err = c.selectCompactionPrefix(ctx, req, recovering, limit)
			if err != nil {
				return compact.Result{}, err
			}
		}
		if len(source.InContextRequest.Messages) == 0 {
			return compact.Result{PromptEvents: compact.PromptEventsFromLatestCompact(req.Events)}, nil
		}
		if reflect.DeepEqual(previousPrefix, source.InContextRequest.Messages) {
			return compact.Result{}, noCompactionPrefix("smaller coverage would resend the same model prefix")
		}
		previousPrefix = source.InContextRequest.Messages
		if attempt == 0 {
			notifyCompactionStarted(ctx)
		}
		text, err := modelCompactMarkdownInContext(ctx, req.Model, source.InContextRequest, prompt)
		if err == nil {
			compactText = text
			break
		}
		// An underestimated synchronous prefix can be reduced. A bound
		// background candidate is indivisible and its original error wins.
		if ctx.Err() != nil || !model.IsContextOverflow(err) || isCompactionOutputError(err) || req.Coverage != nil || attempt == 3 {
			return compact.Result{}, err
		}
		limit = len(compact.EventsAfterLatestCompact(source.Events))
	}
	covered := compact.EventsAfterLatestCompact(source.Events)
	var retained []*session.Event
	// Idle handoff already verifies the completed foreground dispatch and answer.
	if req.Coverage == nil || trigger != "idle_candidate" {
		retained = retainedCompactionInputs(source.Events, lifecycleScopeFromContext(ctx).turnID)
	}
	var retainedIDs []string
	for _, input := range retained {
		retainedIDs = append(retainedIDs, input.ID)
	}
	if req.Coverage == nil && (partial || limit > 0) {
		before := 0
		for _, message := range source.InContextRequest.Messages {
			before += estimateMessageTokens(message)
		}
		if estimateTextTokens(compact.ModelSummaryText(compactText))+estimatePromptEventsTokens(retained, req.Model) >= before {
			return compact.Result{}, noCompactionPrefix("checkpoint did not reduce covered context")
		}
	}
	data := session.CheckpointData{
		Revision:             baseData.Revision + 1,
		ContractVersion:      compact.CompactContractVersion,
		SummarizedThroughID:  lastEventID(covered),
		SummarizedThroughSeq: session.LastEventSeq(covered),
		Generator:            "model_context",
		Trigger:              strings.TrimSpace(trigger),
		SourceEventCount:     len(covered),
		RetainedInputIDs:     retainedIDs,
	}
	compactEvent := buildCompactEvent(req.Session, compactText, data)
	promptEvents := compact.PromptEventsFromLatestCompact(append(append(retained, compactEvent), delta[len(covered):]...))
	usage := c.snapshotUsage(req, promptEventsWithPending(promptEvents, req.PendingEvents))
	data.TotalTokens = usage.TotalTokens
	data.ContextWindowTokens = usage.ContextWindowTokens
	if compactEvent.Meta == nil {
		compactEvent.Meta = map[string]any{}
	}
	compactEvent.Meta[session.CheckpointMetadataKey] = session.CheckpointDataValue(data)
	return compact.Result{
		Compacted:    true,
		CompactText:  compactText,
		CompactEvent: compactEvent,
		PromptEvents: promptEvents,
		Usage:        usage,
	}, nil
}

func (c *codexStyleCompactor) snapshotUsage(req compact.Request, promptEvents []*session.Event) compact.UsageSnapshot {
	window := resolveContextWindowTokens(req.Model, c.cfg.DefaultContextWindowTokens)
	usage, _, _ := snapshotUsageWithResolvedWindowDetailsUsing(promptEvents, window, c.cfg, usageCheckpointSeq(req.Events), func(snapshot providerTokenSnapshot) bool {
		return req.Model == nil || providerSnapshotCompatibleWithLLM(snapshot, req.Model)
	}, promptEstimator(req.Model))
	return usage
}

func computeUsageSnapshotForModel(
	events []*session.Event,
	contextWindow int,
	cfg CompactionConfig,
	provider, modelName string,
	estimate func(*session.Event) int,
) compact.UsageSnapshot {
	promptEvents := compact.PromptEventsFromLatestCompact(events)
	// When a provider omits usage, prefer the prefix recorded from the actual
	// last model-visible request over the static assembly fallback. This reuses
	// the request-boundary fingerprint path and avoids reconstructing ToolSearch
	// visibility or dynamic Spawn specs in the status service.
	if tokens, ok := latestPromptPrefixTokensForIdentity(events, provider, modelName); ok {
		cfg.EstimatedPromptPrefixTokens = tokens
	}
	usage, _, _ := snapshotUsageWithResolvedWindowDetailsUsing(
		promptEvents,
		contextWindow,
		cfg,
		usageCheckpointSeq(events),
		func(snapshot providerTokenSnapshot) bool {
			return providerSnapshotCompatibleWithIdentity(snapshot, provider, modelName)
		},
		estimate,
	)
	return usage
}

func latestPromptPrefixTokensForIdentity(events []*session.Event, provider string, modelName string) (int, bool) {
	provider, modelName = session.StableInvocationIdentity(provider, modelName)
	if provider == "" || modelName == "" {
		return 0, false
	}
	for index := len(events) - 1; index >= 0; index-- {
		event := events[index]
		if event == nil || event.Invocation == nil || event.Invocation.PromptPrefixTokens <= 0 {
			continue
		}
		candidateProvider, candidateModel := session.StableInvocationIdentity(
			event.Invocation.Provider,
			event.Invocation.Model,
		)
		if strings.EqualFold(candidateProvider, provider) && strings.EqualFold(candidateModel, modelName) {
			return event.Invocation.PromptPrefixTokens, true
		}
	}
	return 0, false
}
