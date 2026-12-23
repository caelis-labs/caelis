package kernel

import (
	"context"
	"fmt"
	"strings"
	"sync"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/judgment"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	controlplacement "github.com/caelis-labs/caelis/control/placement"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

const (
	// StateCurrentModelAlias is the durable session-state key for a per-session
	// model reference selected by the TUI. Newer clients store stable model IDs
	// here; older session state may still contain visible model aliases.
	StateCurrentModelAlias = "gateway.current_model_alias"
	// StateCurrentPolicyProfile is the durable session-state key for a
	// per-session policy profile override.
	StateCurrentPolicyProfile = "gateway.current_policy_profile"
	// StateCurrentReasoningEffort is the durable session-state key for a
	// per-session reasoning effort override selected by the TUI.
	StateCurrentReasoningEffort = "gateway.current_reasoning_effort"
	// StateCurrentModelFastMode is the durable session-state key for the
	// explicitly selected model request speed.
	StateCurrentModelFastMode = "gateway.current_model_fast_mode"
	// StateUsageAccounting is the durable non-invocation session-state key for
	// token usage bookkeeping that must not enter canonical prompt history.
	StateUsageAccounting = "gateway.usage.v1"
)

type ModelResolution struct {
	Model model.LLM
	// ProfileID is the Control-owned selectable identity that produced Model.
	// The current main Session is provider-backed; hosts must supply its
	// provider ModelProfile rather than making tool assembly derive it again.
	ProfileID              string
	ReasoningEffort        string
	DefaultReasoningEffort string
	// MinimumReasoningEffort is empty when the model declares no ranked selector.
	MinimumReasoningEffort string
	FastMode               bool
}

type ModelLookup interface {
	ResolveModel(context.Context, string, int) (ModelResolution, error)
}

// RequestSelection supplies replaceable request inputs and their revision
// guard. The resolver owns prompt, tool and request construction.
type RequestSelection struct {
	Model    ModelResolution
	Tools    []tool.Tool
	Augment  ToolAugmenter
	Snapshot agent.ModelRequestSnapshot
}

type AssemblyResolverConfig struct {
	AdmitTurn           func(context.Context, TurnIntent) error
	SelectRequest       func(context.Context) (RequestSelection, error)
	ControllerAdmission func(context.Context, TurnIntent) (*agent.ControllerPromptAdmission, error)

	Sessions          session.StateReader
	Assembly          assembly.ResolvedAssembly
	DefaultModelAlias string
	ContextWindow     int
	ModelLookup       ModelLookup
	Tools             []tool.Tool
	AgentName         string
	BaseMetadata      map[string]any
	ToolAugmenter     ToolAugmenter
	// ApprovalModelResolver optionally returns the fully configured model for
	// the Control-managed approval reviewer. handled=false preserves the current
	// Session model behavior.
	ApprovalModelResolver func(context.Context, session.SessionRef) (resolved model.LLM, handled bool, err error)
	// SessionApprovalModel prepares a private reviewer using the current
	// Session selection when no independent reviewer was resolved.
	SessionApprovalModel func(ModelResolution) model.LLM
	// ApprovalConfigurationSnapshot freezes Control selection inputs for a review.
	ApprovalConfigurationSnapshot func(context.Context) (context.Context, error)
	// ApprovalJudgmentResolver selects an optional classifier.
	ApprovalJudgmentResolver func(context.Context, session.SessionRef) (judgment.Evaluator, error)
}

// AssemblyResolver owns one detached configuration. Only ModelLookup and
// DefaultModelAlias change after construction, always as a pair under mu.
type AssemblyResolver struct {
	mu     sync.RWMutex
	config AssemblyResolverConfig
}

type ToolAugmenter func(context.Context, ToolAugmentContext) (ToolAugmentation, error)

type ToolAugmentContext struct {
	SessionRef session.SessionRef
	State      map[string]any
	Session    controlplacement.SessionContext
}

type ToolAugmentation struct {
	DeferredTools              tool.Source
	Tools                      []tool.Tool
	Metadata                   map[string]any
	ResolveSessionInstructions agent.SessionInstructionsResolver
}

type modelFallbackPolicy interface {
	UseDefaultForMissingAlias(string) bool
}

func NewAssemblyResolver(cfg AssemblyResolverConfig) (*AssemblyResolver, error) {
	if cfg.ModelLookup == nil {
		return nil, fmt.Errorf("gateway: model lookup is required")
	}
	cfg.AgentName = firstNonEmptyString(cfg.AgentName, "main")
	cfg.DefaultModelAlias = strings.TrimSpace(cfg.DefaultModelAlias)
	cfg.Assembly = assembly.CloneResolvedAssembly(cfg.Assembly)
	cfg.Tools = append([]tool.Tool(nil), cfg.Tools...)
	cfg.BaseMetadata = session.CloneState(cfg.BaseMetadata)
	return &AssemblyResolver{config: cfg}, nil
}

// SetModelLookup replaces the model lookup used by ResolveTurn. This supports
// runtime model reconfiguration (e.g. /connect).
func (r *AssemblyResolver) SetModelLookup(lookup ModelLookup, defaultAlias string) {
	if r == nil || lookup == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.config.ModelLookup = lookup
	r.config.DefaultModelAlias = strings.TrimSpace(defaultAlias)
}

func (r *AssemblyResolver) ResolveTurn(ctx context.Context, intent TurnIntent) (ResolvedTurn, error) {
	cfg := r.snapshot()
	if cfg.AdmitTurn != nil {
		if err := cfg.AdmitTurn(ctx, intent); err != nil {
			return ResolvedTurn{}, err
		}
	}
	return r.resolve(ctx, cfg, intent, false)
}

// ResolveCompaction samples the same request inputs without admitting a user turn.
func (r *AssemblyResolver) ResolveCompaction(ctx context.Context, ref session.SessionRef) (ResolvedTurn, error) {
	return r.resolve(ctx, r.snapshot(), TurnIntent{SessionRef: ref}, false)
}

func (r *AssemblyResolver) ResolveControllerTurn(ctx context.Context, intent TurnIntent) (ResolvedTurn, error) {
	return r.resolve(ctx, r.snapshot(), intent, true)
}

func (r *AssemblyResolver) resolve(ctx context.Context, cfg AssemblyResolverConfig, intent TurnIntent, controller bool) (ResolvedTurn, error) {
	state, err := r.snapshotState(ctx, intent.SessionRef)
	if err != nil {
		return ResolvedTurn{}, err
	}
	var guard *agent.ControllerPromptAdmission
	if controller && cfg.ControllerAdmission != nil {
		guard, err = cfg.ControllerAdmission(ctx, intent)
		if err != nil {
			return ResolvedTurn{}, err
		}
	}
	var spec agent.AgentSpec
	if guard == nil {
		spec, _, err = cfg.requestSpec(ctx, intent, state, controller)
		if err != nil {
			return ResolvedTurn{}, err
		}
		if !controller && cfg.SelectRequest != nil {
			spec.ResolveModelRequest = func(ctx context.Context) (agent.ModelRequestSnapshot, error) {
				next, snapshot, err := cfg.requestSpec(ctx, intent, state, false)
				if err != nil {
					return agent.ModelRequestSnapshot{}, err
				}
				snapshot.Model, snapshot.Tools, snapshot.DeferredTools = next.Model, next.Tools, next.DeferredTools
				snapshot.Request = next.Request
				snapshot.Reasoning.Effort = stringMetadata(next.Metadata, "reasoning_effort")
				if prompt := stringMetadata(next.Metadata, "system_prompt"); prompt != "" {
					snapshot.Instructions = []model.Part{model.NewTextPart(prompt)}
				}
				return snapshot, nil
			}
		}
	}
	return ResolvedTurn{
		RunRequest: agent.RunRequest{
			SessionRef:       intent.SessionRef,
			InputKind:        intent.InputKind,
			Input:            intent.Input,
			DisplayInput:     strings.TrimSpace(intent.DisplayInput),
			ContentParts:     append([]model.ContentPart(nil), intent.ContentParts...),
			Inputs:           agent.CloneAgentCommunicationInputs(intent.Inputs),
			InputActor:       session.CloneActorRef(intent.InputActor),
			AgentSpec:        spec,
			ControllerPrompt: guard,
		},
	}, nil
}

func (cfg AssemblyResolverConfig) requestSpec(ctx context.Context, intent TurnIntent, state map[string]any, controller bool) (agent.AgentSpec, agent.ModelRequestSnapshot, error) {
	var selection RequestSelection
	var err error
	switch {
	case controller:
	case cfg.SelectRequest != nil:
		selection, err = cfg.SelectRequest(ctx)
		cfg.Tools, cfg.ToolAugmenter = selection.Tools, selection.Augment
		// Durable host selectors must never override an admitted revision.
		state = session.CloneState(state)
		delete(state, StateCurrentModelAlias)
		delete(state, StateCurrentReasoningEffort)
		delete(state, StateCurrentModelFastMode)
		delete(state, StateCurrentPolicyProfile)
	default:
		alias := resolveModelAliasWith(cfg.ModelLookup, cfg.DefaultModelAlias, state, intent.ModelHint)
		selection.Model, err = cfg.ModelLookup.ResolveModel(ctx, alias, cfg.ContextWindow)
	}
	if err != nil {
		return agent.AgentSpec{}, agent.ModelRequestSnapshot{}, err
	}
	spec, err := resolveAgentSpecWith(ctx, cfg, intent, state, selection.Model)
	return spec, selection.Snapshot, err
}

// ResolveApprovalModel resolves the configured approval-review model, falling
// back to the model currently selected for the Session.
func (r *AssemblyResolver) ResolveApprovalModel(ctx context.Context, ref session.SessionRef) (model.LLM, error) {
	snap := r.snapshot()
	if snap.ModelLookup == nil {
		return nil, fmt.Errorf("gateway: model lookup is required")
	}
	if snap.ApprovalModelResolver != nil {
		resolved, handled, err := snap.ApprovalModelResolver(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("gateway: resolve approval model: %w", err)
		}
		if handled {
			if resolved == nil {
				return nil, fmt.Errorf("gateway: approval model resolver returned no model")
			}
			return resolved, nil
		}
	}
	state, err := r.snapshotState(ctx, ref)
	if err != nil {
		return nil, err
	}
	model, err := snap.ModelLookup.ResolveModel(ctx, resolveModelAliasWith(snap.ModelLookup, snap.DefaultModelAlias, state, ""), snap.ContextWindow)
	if err != nil {
		return nil, err
	}
	if snap.SessionApprovalModel != nil {
		model.ReasoningEffort = effectiveReasoningEffort(state, snap.BaseMetadata, model)
		return snap.SessionApprovalModel(model), nil
	}
	return model.Model, nil
}

func resolveModelAliasWith(lookup ModelLookup, defaultAlias string, state map[string]any, hint string) string {
	alias := strings.TrimSpace(hint)
	if alias == "" {
		alias = CurrentModelAlias(state)
		if policy, ok := lookup.(modelFallbackPolicy); ok && alias != "" && policy.UseDefaultForMissingAlias(alias) {
			alias = ""
		}
	}
	if alias == "" {
		alias = defaultAlias
	}
	return alias
}

// The assembly is read-only. Tools and metadata are copied when constructing
// the per-turn AgentSpec, before they can escape to a caller.
func (r *AssemblyResolver) snapshot() AssemblyResolverConfig {
	if r == nil {
		return AssemblyResolverConfig{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.config
}

func (r *AssemblyResolver) snapshotState(ctx context.Context, ref session.SessionRef) (map[string]any, error) {
	if r == nil || r.config.Sessions == nil || strings.TrimSpace(ref.SessionID) == "" {
		return map[string]any{}, nil
	}
	state, err := r.config.Sessions.SnapshotState(ctx, ref)
	if err != nil {
		return nil, wrapSessionError(err)
	}
	return state, nil
}

func resolveAgentSpecWith(ctx context.Context, snap AssemblyResolverConfig, intent TurnIntent, state map[string]any, modelResolution ModelResolution) (agent.AgentSpec, error) {
	metadata, err := resolveMetadataWith(snap.BaseMetadata, snap.Assembly, intent, state, modelResolution)
	if err != nil {
		return agent.AgentSpec{}, err
	}
	fastMode := modelResolution.FastMode
	if selected, ok := CurrentModelFastMode(state); ok {
		fastMode = selected
	} else if CurrentModelAlias(state) != "" {
		// Provider aliases written before fast mode existed remain explicit
		// standard-speed selections rather than inheriting a later Host default.
		fastMode = false
	}
	modelResolution.FastMode = fastMode
	tools := append([]tool.Tool(nil), snap.Tools...)
	var deferredTools tool.Source
	var resolveSessionInstructions agent.SessionInstructionsResolver
	if snap.ToolAugmenter != nil {
		augmentation, err := snap.ToolAugmenter(ctx, ToolAugmentContext{
			SessionRef: intent.SessionRef,
			State:      cloneMap(state),
			Session:    toolAugmentSessionContext(metadata, modelResolution),
		})
		if err != nil {
			return agent.AgentSpec{}, err
		}
		tools = append(tools, augmentation.Tools...)
		deferredTools = augmentation.DeferredTools
		resolveSessionInstructions = augmentation.ResolveSessionInstructions
		for key, value := range augmentation.Metadata {
			if strings.TrimSpace(key) == "" {
				continue
			}
			metadata[key] = value
		}
	}
	request := agent.ModelRequestOptions{}
	if fastMode {
		request.ServiceTier = model.ServiceTierPriority
	}
	return agent.AgentSpec{
		Name:                       snap.AgentName,
		Model:                      modelResolution.Model,
		Tools:                      tools,
		DeferredTools:              deferredTools,
		ResolveSessionInstructions: resolveSessionInstructions,
		Request:                    request,
		Metadata:                   metadata,
	}, nil
}

func toolAugmentSessionContext(metadata map[string]any, modelResolution ModelResolution) controlplacement.SessionContext {
	profileID := strings.TrimSpace(modelResolution.ProfileID)
	if profileID == "" {
		// An ACP-controlled Turn has no local provider selection and must not
		// advertise self. Keep the placement input atomic instead of combining
		// an absent profile with an effort inherited from generic metadata.
		return controlplacement.SessionContext{}
	}
	effort := stringMetadata(metadata, "reasoning_effort")
	if effort == "" {
		// A ModelProfile always has an explicit effort capability. Provider
		// models without reasoning selectors materialize that capability as the
		// canonical "none" value even when runtime model metadata omits it.
		effort = "none"
	}
	speed := ""
	if modelResolution.FastMode {
		speed = "fast"
	}
	return controlplacement.SessionContext{ProfileID: profileID, Effort: effort, Speed: speed}
}

func resolveMetadataWith(baseMetadata map[string]any, resolved assembly.ResolvedAssembly, intent TurnIntent, state map[string]any, modelResolution ModelResolution) (map[string]any, error) {
	metadata := session.CloneState(baseMetadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	if err := applyAssemblySelections(metadata, resolved, strings.TrimSpace(intent.ModeName), state); err != nil {
		return nil, err
	}
	profile := CurrentPolicyProfile(state)
	if profile == "" {
		profile = policyapi.NormalizeProfileName(stringMetadata(metadata, policyapi.MetadataPolicyProfile))
	}
	if profile != "" {
		metadata[policyapi.MetadataPolicyProfile] = profile
	}
	delete(metadata, policyapi.MetadataLegacyPolicyMode)
	if reasoning := effectiveReasoningEffort(state, metadata, modelResolution); reasoning != "" {
		metadata["reasoning_effort"] = reasoning
	}
	return metadata, nil
}

func effectiveReasoningEffort(state, metadata map[string]any, resolved ModelResolution) string {
	return firstNonEmptyString(CurrentReasoningEffort(state), stringMetadata(metadata, "reasoning_effort"),
		resolved.ReasoningEffort, resolved.DefaultReasoningEffort)
}

// CurrentModelAlias returns the selected per-session model reference from one
// session state snapshot. The value may be a stable model ID or a legacy alias.
func CurrentModelAlias(state map[string]any) string {
	return stringMetadata(state, StateCurrentModelAlias)
}

// CurrentReasoningEffort returns the selected per-session reasoning override
// from one session state snapshot.
func CurrentReasoningEffort(state map[string]any) string {
	return stringMetadata(state, StateCurrentReasoningEffort)
}

// CurrentModelFastMode returns the explicit per-session fast-mode selection and
// whether the durable state contains that selection.
func CurrentModelFastMode(state map[string]any) (bool, bool) {
	value, ok := state[StateCurrentModelFastMode].(bool)
	return value, ok
}

// CurrentSessionModeOrDefault resolves the active approval mode for this Session.
func CurrentSessionModeOrDefault(state map[string]any, fallback string) string {
	return string(CurrentApprovalModeOrDefault(state, NormalizeApprovalMode(fallback)))
}

// CurrentPolicyProfile normalizes the Session policy override, if present.
func CurrentPolicyProfile(state map[string]any) string {
	return policyapi.NormalizeProfileName(stringMetadata(state, StateCurrentPolicyProfile))
}

func applyAssemblySelections(metadata map[string]any, resolved assembly.ResolvedAssembly, requestedMode string, state map[string]any) error {
	if len(resolved.Modes) == 0 && len(resolved.Configs) == 0 {
		return nil
	}

	modeID := requestedMode
	if modeID == "" {
		modeID = assembly.CurrentModeID(state)
	}
	if modeID == "" {
		modeID = assembly.DefaultModeID(resolved.Modes)
	}
	if modeID != "" {
		mode, ok := assembly.LookupMode(resolved, modeID)
		if !ok {
			return &Error{
				Kind:        KindValidation,
				Code:        CodeModeNotFound,
				UserVisible: true,
				Message:     fmt.Sprintf("gateway: unknown mode %q", modeID),
			}
		}
		assembly.ApplyRuntimeOverrides(metadata, mode.Runtime)
	}

	selected := assembly.CurrentConfigValues(state)
	for _, config := range resolved.Configs {
		id := strings.TrimSpace(config.ID)
		if id == "" {
			continue
		}
		if option, ok := config.SelectedOption(selected[id]); ok {
			assembly.ApplyRuntimeOverrides(metadata, option.Runtime)
		}
	}
	return nil
}

func stringMetadata(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ResolveApprovalJudgment selects an explicitly configured classifier. Nil
// keeps the existing session-model fallback without constructing a fake LLM.
func (r *AssemblyResolver) ResolveApprovalJudgment(ctx context.Context, ref session.SessionRef) (judgment.Evaluator, error) {
	resolver := r.snapshot().ApprovalJudgmentResolver
	if resolver == nil {
		return nil, nil
	}
	return resolver(ctx, ref)
}

func (r *AssemblyResolver) SnapshotApprovalConfiguration(ctx context.Context, _ session.SessionRef) (context.Context, error) {
	if capture := r.snapshot().ApprovalConfigurationSnapshot; capture != nil {
		return capture(ctx)
	}
	return ctx, nil
}
