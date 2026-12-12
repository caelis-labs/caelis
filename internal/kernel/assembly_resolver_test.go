package kernel

import (
	"context"
	"fmt"
	"iter"
	"sync"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestAssemblyResolverAppliesAssemblyStateAndModelDefaults(t *testing.T) {
	t.Parallel()

	cfg := AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{
				assembly.StateCurrentModeID: "plan",
				assembly.StateCurrentConfigValues: map[string]any{
					"sandbox": "workspace_write",
				},
			}, nil
		}),
		Assembly: assembly.ResolvedAssembly{
			Modes: []assembly.ModeConfig{
				{
					ID: "default",
					Runtime: assembly.RuntimeOverrides{
						SystemPrompt: "default prompt",
					},
				},
				{
					ID: "plan",
					Runtime: assembly.RuntimeOverrides{
						SystemPrompt: "plan prompt",
						Reasoning: model.ReasoningConfig{
							Effort:       "high",
							BudgetTokens: 64,
						},
					},
				},
			},
			Configs: []assembly.ConfigOption{
				{
					ID:           "sandbox",
					DefaultValue: "read_only",
					Options: []assembly.ConfigSelectOption{
						{Value: "read_only"},
						{Value: "workspace_write", Runtime: assembly.RuntimeOverrides{
							PolicyMode:      "workspace_write",
							ExtraWriteRoots: []string{"/tmp/ws"},
						}},
					},
				},
			},
		},
		DefaultModelAlias: "mini",
		ContextWindow:     16384,
		ModelLookup: modelLookupFunc(func(_ context.Context, alias string, contextWindow int) (ModelResolution, error) {
			if alias != "mini" || contextWindow != 16384 {
				t.Fatalf("ResolveModel(alias=%q, contextWindow=%d)", alias, contextWindow)
			}
			return ModelResolution{
				Model:                  fakeLLM{name: "mini"},
				DefaultReasoningEffort: "medium",
			}, nil
		}),
		BaseMetadata: map[string]any{
			"system_prompt": "base prompt",
			"labels":        []string{"original"},
		},
	}
	resolver, err := NewAssemblyResolver(cfg)
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}

	cfg.Assembly.Configs[0].Options[1].Runtime.ExtraWriteRoots[0] = "/caller"
	cfg.BaseMetadata["labels"].([]string)[0] = "caller"
	turn, err := resolver.ResolveTurn(context.Background(), TurnIntent{
		SessionRef: session.SessionRef{SessionID: "s1"},
		Input:      "hello",
	})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	meta := turn.RunRequest.AgentSpec.Metadata
	if got := meta["system_prompt"]; got != "plan prompt" {
		t.Fatalf("system_prompt = %#v", got)
	}
	if got := meta["reasoning_effort"]; got != "high" {
		t.Fatalf("reasoning_effort = %#v", got)
	}
	if got := meta["reasoning_budget_tokens"]; got != 64 {
		t.Fatalf("reasoning_budget_tokens = %#v", got)
	}
	if got := meta[policyapi.MetadataPolicyProfile]; got != policyapi.ProfileWorkspaceWrite {
		t.Fatalf("policy_profile = %#v", got)
	}
	check := func(meta map[string]any) {
		t.Helper()
		if got := meta["labels"].([]string)[0]; got != "original" {
			t.Fatalf("resolver shares mutable metadata with %s", got)
		}
		if got := meta[policyapi.MetadataWritableRoots].([]string)[0]; got != "/tmp/ws" {
			t.Fatalf("writable root = %q, want /tmp/ws", got)
		}
	}
	check(meta)
	meta["labels"].([]string)[0] = "previous turn"
	meta[policyapi.MetadataWritableRoots].([]string)[0] = "/previous"
	next, err := resolver.ResolveControllerTurn(t.Context(), TurnIntent{SessionRef: session.SessionRef{SessionID: "s1"}})
	if err != nil {
		t.Fatal(err)
	}
	check(next.RunRequest.AgentSpec.Metadata)
}

func TestAssemblyResolverMapsFastModeToRequestServiceTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		state           map[string]any
		resolutionFast  bool
		wantServiceTier model.ServiceTier
	}{
		{name: "resolution fast without session key", resolutionFast: true, wantServiceTier: model.ServiceTierPriority},
		{name: "resolution off without session key"},
		{name: "legacy alias without speed remains off", state: map[string]any{StateCurrentModelAlias: "provider:model"}, resolutionFast: true},
		{name: "session true overrides resolution off", state: map[string]any{StateCurrentModelFastMode: true}, wantServiceTier: model.ServiceTierPriority},
		{name: "session false overrides resolution on", state: map[string]any{StateCurrentModelFastMode: false}, resolutionFast: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := tt.state
			if state == nil {
				state = map[string]any{}
			}
			resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
				Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
					return state, nil
				}),
				DefaultModelAlias: "mini",
				ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
					return ModelResolution{Model: fakeLLM{name: "mini"}, FastMode: tt.resolutionFast}, nil
				}),
			})
			if err != nil {
				t.Fatalf("NewAssemblyResolver() error = %v", err)
			}
			turn, err := resolver.ResolveTurn(context.Background(), TurnIntent{
				SessionRef: session.SessionRef{SessionID: "s1"},
				Input:      "hello",
			})
			if err != nil {
				t.Fatalf("ResolveTurn() error = %v", err)
			}
			if got := turn.RunRequest.AgentSpec.Request.ServiceTier; got != tt.wantServiceTier {
				t.Fatalf("AgentSpec.Request.ServiceTier = %q, want %q", got, tt.wantServiceTier)
			}
			if _, ok := turn.RunRequest.AgentSpec.Metadata["fast_mode"]; ok {
				t.Fatalf("metadata fast_mode = %#v, want typed request ServiceTier only", turn.RunRequest.AgentSpec.Metadata["fast_mode"])
			}
			if _, ok := turn.RunRequest.AgentSpec.Metadata["service_tier"]; ok {
				t.Fatalf("metadata service_tier = %#v, want typed request ServiceTier only", turn.RunRequest.AgentSpec.Metadata["service_tier"])
			}
		})
	}
}

func TestAssemblyResolverSessionReasoningOverridesModeAndModelDefault(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{
				StateCurrentReasoningEffort: "none",
				assembly.StateCurrentModeID: "plan",
			}, nil
		}),
		Assembly: assembly.ResolvedAssembly{
			Modes: []assembly.ModeConfig{{
				ID: "plan",
				Runtime: assembly.RuntimeOverrides{
					Reasoning: model.ReasoningConfig{Effort: "high"},
				},
			}},
		},
		DefaultModelAlias: "mini",
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			return ModelResolution{
				Model:                  fakeLLM{name: "mini"},
				DefaultReasoningEffort: "medium",
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}
	turn, err := resolver.ResolveTurn(context.Background(), TurnIntent{
		SessionRef: session.SessionRef{SessionID: "s1"},
		Input:      "hello",
	})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if got := turn.RunRequest.AgentSpec.Metadata["reasoning_effort"]; got != "none" {
		t.Fatalf("reasoning_effort = %#v, want session override none", got)
	}
}

func TestAssemblyResolverApprovalModelResolverOverridesSessionModel(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{StateCurrentModelAlias: "session-model"}, nil
		}),
		DefaultModelAlias: "default-model",
		ApprovalModelResolver: func(_ context.Context, ref session.SessionRef) (model.LLM, bool, error) {
			if ref.SessionID != "s1" {
				t.Fatalf("approval model Session = %#v", ref)
			}
			return fakeLLM{name: "guardian-model"}, true, nil
		},
		ModelLookup: modelLookupFunc(func(_ context.Context, alias string, _ int) (ModelResolution, error) {
			t.Fatalf("ResolveModel(%q) called despite configured Guardian model", alias)
			return ModelResolution{}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}
	resolved, err := resolver.ResolveApprovalModel(context.Background(), session.SessionRef{SessionID: "s1"})
	if err != nil {
		t.Fatalf("ResolveApprovalModel() error = %v", err)
	}
	if resolved == nil || resolved.Name() != "guardian-model" {
		t.Fatalf("ResolveApprovalModel() = %#v, want guardian-model", resolved)
	}
}

func TestAssemblyResolverToolAugmenterReceivesEffectiveModelAndEffort(t *testing.T) {
	t.Parallel()

	var got ToolAugmentContext
	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{
				StateCurrentModelAlias:      "provider/model-id",
				StateCurrentReasoningEffort: "high",
			}, nil
		}),
		DefaultModelAlias: "fallback",
		ModelLookup: modelLookupFunc(func(_ context.Context, alias string, _ int) (ModelResolution, error) {
			if alias != "provider/model-id" {
				t.Fatalf("ResolveModel alias = %q", alias)
			}
			return ModelResolution{Model: fakeLLM{name: "selected"}, ProfileID: "provider:provider/model-id", DefaultReasoningEffort: "medium"}, nil
		}),
		ToolAugmenter: func(_ context.Context, ctx ToolAugmentContext) (ToolAugmentation, error) {
			got = ctx
			return ToolAugmentation{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}
	_, err = resolver.ResolveTurn(context.Background(), TurnIntent{SessionRef: session.SessionRef{SessionID: "s1"}})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if got.Session.ProfileID != "provider:provider/model-id" || got.Session.Effort != "high" {
		t.Fatalf("ToolAugmentContext = %#v", got)
	}
}

func TestAssemblyResolverToolAugmenterReceivesNoneForProviderWithoutReasoningSelector(t *testing.T) {
	t.Parallel()

	var got ToolAugmentContext
	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{}, nil
		}),
		DefaultModelAlias: "provider/model-id",
		ModelLookup: modelLookupFunc(func(_ context.Context, alias string, _ int) (ModelResolution, error) {
			if alias != "provider/model-id" {
				t.Fatalf("ResolveModel alias = %q", alias)
			}
			return ModelResolution{
				Model:     fakeLLM{name: "selected"},
				ProfileID: "provider:provider/model-id",
			}, nil
		}),
		ToolAugmenter: func(_ context.Context, ctx ToolAugmentContext) (ToolAugmentation, error) {
			got = ctx
			return ToolAugmentation{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}
	if _, err := resolver.ResolveTurn(context.Background(), TurnIntent{SessionRef: session.SessionRef{SessionID: "s1"}}); err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if got.Session.ProfileID != "provider:provider/model-id" || got.Session.Effort != "none" {
		t.Fatalf("ToolAugmentContext = %#v, want provider profile with effort none", got)
	}
}

func TestAssemblyResolverIgnoresRetiredSessionModes(t *testing.T) {
	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{
				"gateway.current_session_mode": "manual", "gateway.current_sandbox_mode": "full-access",
				StateCurrentPolicyProfile: "read-only",
			}, nil
		}),
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			return ModelResolution{Model: fakeLLM{name: "selected"}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	intent := TurnIntent{SessionRef: session.SessionRef{SessionID: "s1"}}
	for _, resolve := range []func(context.Context, TurnIntent) (ResolvedTurn, error){resolver.ResolveTurn, resolver.ResolveControllerTurn} {
		turn, err := resolve(t.Context(), intent)
		if err != nil {
			t.Fatal(err)
		}
		if got := turn.RunRequest.AgentSpec.Metadata[policyapi.MetadataPolicyProfile]; got != "read-only" {
			t.Fatalf("policy profile = %v, want read-only", got)
		}
	}
}

func TestAssemblyResolverDoesNotInventPolicyProfile(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{}, nil
		}),
		DefaultModelAlias: "mini",
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			return ModelResolution{Model: fakeLLM{name: "mini"}}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}
	turn, err := resolver.ResolveTurn(context.Background(), TurnIntent{
		SessionRef: session.SessionRef{SessionID: "s1"},
		Input:      "hello",
	})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if _, ok := turn.RunRequest.AgentSpec.Metadata[policyapi.MetadataPolicyProfile]; ok {
		t.Fatalf("policy_profile = %#v, want runtime default policy to remain authoritative", turn.RunRequest.AgentSpec.Metadata[policyapi.MetadataPolicyProfile])
	}
}

func TestAssemblyResolverControllerTurnPreservesPolicyMetadataWithoutModelLookup(t *testing.T) {
	t.Parallel()

	modelCalls := 0
	var augmented ToolAugmentContext
	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{
				StateCurrentApprovalMode:    "manual",
				assembly.StateCurrentModeID: "plan",
			}, nil
		}),
		Assembly: assembly.ResolvedAssembly{
			Modes: []assembly.ModeConfig{{
				ID: "plan",
				Runtime: assembly.RuntimeOverrides{
					PolicyMode:     "auto-review",
					SystemPrompt:   "controller prompt",
					ExtraReadRoots: []string{"/tmp/read"},
				},
			}},
		},
		DefaultModelAlias: "mini",
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			modelCalls++
			return ModelResolution{Model: fakeLLM{name: "mini"}}, nil
		}),
		BaseMetadata: map[string]any{"reasoning_effort": "high"},
		ToolAugmenter: func(_ context.Context, ctx ToolAugmentContext) (ToolAugmentation, error) {
			augmented = ctx
			return ToolAugmentation{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}

	turn, err := resolver.ResolveControllerTurn(context.Background(), TurnIntent{
		SessionRef: session.SessionRef{SessionID: "s1"},
		Input:      "hello",
	})
	if err != nil {
		t.Fatalf("ResolveControllerTurn() error = %v", err)
	}
	if modelCalls != 0 {
		t.Fatalf("model lookup calls = %d, want 0", modelCalls)
	}
	if augmented.Session.ProfileID != "" || augmented.Session.Effort != "" {
		t.Fatalf("controller ToolAugmentContext.Session = %#v, want zero value", augmented.Session)
	}
	meta := turn.RunRequest.AgentSpec.Metadata
	if _, ok := meta[policyapi.MetadataPolicyProfile]; ok {
		t.Fatalf("policy_profile = %#v, want legacy approval mode omitted from policy profile", meta[policyapi.MetadataPolicyProfile])
	}
	if got := meta["system_prompt"]; got != "controller prompt" {
		t.Fatalf("system_prompt = %#v, want assembly metadata", got)
	}
	if roots, _ := meta[policyapi.MetadataExtraReadRoots].([]string); len(roots) != 1 || roots[0] != "/tmp/read" {
		t.Fatalf("policy_extra_read_roots = %#v, want assembly roots", meta[policyapi.MetadataExtraReadRoots])
	}
	if turn.RunRequest.AgentSpec.Model != nil {
		t.Fatalf("controller AgentSpec.Model = %#v, want nil without model resolution", turn.RunRequest.AgentSpec.Model)
	}
}

func TestAssemblyResolverIntentModeOverridesState(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions: snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) {
			return map[string]any{assembly.StateCurrentModeID: "plan"}, nil
		}),
		Assembly: assembly.ResolvedAssembly{
			Modes: []assembly.ModeConfig{
				{ID: "default", Runtime: assembly.RuntimeOverrides{SystemPrompt: "default prompt"}},
				{ID: "plan", Runtime: assembly.RuntimeOverrides{SystemPrompt: "plan prompt"}},
			},
		},
		DefaultModelAlias: "mini",
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			return ModelResolution{Model: fakeLLM{name: "mini"}}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}

	turn, err := resolver.ResolveTurn(context.Background(), TurnIntent{
		SessionRef: session.SessionRef{SessionID: "s1"},
		ModeName:   "default",
	})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if got := turn.RunRequest.AgentSpec.Metadata["system_prompt"]; got != "default prompt" {
		t.Fatalf("system_prompt = %#v", got)
	}
}

func TestAssemblyResolverRejectsUnknownMode(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Assembly: assembly.ResolvedAssembly{
			Modes: []assembly.ModeConfig{{ID: "default"}},
		},
		DefaultModelAlias: "mini",
		ModelLookup: modelLookupFunc(func(context.Context, string, int) (ModelResolution, error) {
			return ModelResolution{Model: fakeLLM{name: "mini"}}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}

	_, err = resolver.ResolveTurn(context.Background(), TurnIntent{ModeName: "missing"})
	if err == nil {
		t.Fatal("ResolveTurn() error = nil, want invalid request")
	}
	var gwErr *Error
	if !As(err, &gwErr) || gwErr.Code != CodeModeNotFound {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
}

func TestCurrentApprovalModeOrDefaultUsesFallbackOnlyWithoutOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state map[string]any
		want  ApprovalMode
	}{
		{name: "empty uses manual fallback", state: map[string]any{}, want: ApprovalModeManual},
		{name: "explicit approval mode overrides fallback", state: map[string]any{StateCurrentApprovalMode: "auto-review"}, want: ApprovalModeAutoReview},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			if got := CurrentApprovalModeOrDefault(tt.state, ApprovalModeManual); got != tt.want {
				t.Fatalf("CurrentApprovalModeOrDefault(%#v, manual) = %q, want %q", tt.state, got, tt.want)
			}
			if got := CurrentSessionModeOrDefault(tt.state, string(ApprovalModeManual)); got != string(tt.want) {
				t.Fatalf("CurrentSessionModeOrDefault(%#v, manual) = %q, want %q", tt.state, got, tt.want)
			}
		})
	}
}

func TestAssemblyResolverConcurrentSetModelLookupAndResolveTurn(t *testing.T) {
	t.Parallel()

	resolver, err := NewAssemblyResolver(AssemblyResolverConfig{
		Sessions:          snapshotStateFunc(func(context.Context, session.SessionRef) (map[string]any, error) { return map[string]any{}, nil }),
		DefaultModelAlias: "mini",
		ContextWindow:     1024,
		ModelLookup:       namedModelLookup("mini"),
	})
	if err != nil {
		t.Fatalf("NewAssemblyResolver() error = %v", err)
	}

	intent := TurnIntent{SessionRef: session.SessionRef{SessionID: "s1"}}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range []string{"mini", "large"} {
		wg.Go(func() {
			<-start
			for range 200 {
				resolver.SetModelLookup(namedModelLookup(name), name)
			}
		})
		wg.Go(func() {
			<-start
			for range 200 {
				if _, err := resolver.ResolveTurn(t.Context(), intent); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	resolver.SetModelLookup(namedModelLookup("large"), "large")
	turn, err := resolver.ResolveTurn(t.Context(), intent)
	if err != nil || turn.RunRequest.AgentSpec.Model.Name() != "large" {
		t.Fatalf("last model lookup was not applied: %v", err)
	}
}

func namedModelLookup(name string) ModelLookup {
	return modelLookupFunc(func(_ context.Context, alias string, _ int) (ModelResolution, error) {
		if alias != name {
			return ModelResolution{}, fmt.Errorf("lookup %q received default alias %q", name, alias)
		}
		return ModelResolution{Model: fakeLLM{name: name}}, nil
	})
}

type modelLookupFunc func(context.Context, string, int) (ModelResolution, error)

func (f modelLookupFunc) ResolveModel(ctx context.Context, alias string, contextWindow int) (ModelResolution, error) {
	return f(ctx, alias, contextWindow)
}

type snapshotStateFunc func(context.Context, session.SessionRef) (map[string]any, error)

func (f snapshotStateFunc) SnapshotState(ctx context.Context, ref session.SessionRef) (map[string]any, error) {
	return f(ctx, ref)
}

type fakeLLM struct {
	name string
}

func (f fakeLLM) Name() string { return f.name }
func (f fakeLLM) Generate(context.Context, *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(func(*model.StreamEvent, error) bool) {}
}
