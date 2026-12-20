package gatewayapp

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/internal/kernel"
)

// An unbound Guardian leaves selection to the AssemblyResolver's current
// Session model, which can differ from the Host's default model.
func (s *runtimeComposition) resolveGuardianAgentModel(ctx context.Context, contextWindow int) (model.LLM, bool, error) {
	ctx, err := s.captureTeamSnapshot(ctx)
	if err != nil {
		return nil, false, err
	}
	snapshot, err := s.placementSnapshot(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, bound := agentbinding.Lookup(snapshot.placement.Bindings, agentbinding.HandleGuardian); !bound {
		return nil, false, nil
	}
	resolved, bound, err := s.resolveSystemAgentModel(ctx, agentbinding.HandleGuardian, contextWindow)
	if err != nil {
		return nil, false, err
	}
	return guardianFixedModel(resolved), bound, nil
}

func guardianFixedModel(resolved kernel.ModelResolution) model.LLM {
	resolved.Model = model.WithoutRetry(resolved.Model)
	return withSystemAgentReasoningEffort(resolved)
}

// guardianSessionModel keeps the Session's model and effective effort together.
// A new wrapper belongs to one review, including any subsequent query steps.
func guardianSessionModel(main kernel.ModelResolution) model.LLM {
	// Inheriting the model does not opt Guardian into a paid priority tier.
	main.FastMode = false
	lowest := main.MinimumReasoningEffort
	if lowest == "" || lowest == main.ReasoningEffort {
		return guardianFixedModel(main)
	}
	return &guardianEffortModel{
		systemAgentReasoningModel: systemAgentReasoningModel{inner: model.WithoutRetry(main.Model), effort: lowest},
		mainEffort:                main.ReasoningEffort,
	}
}

type guardianEffortModel struct {
	systemAgentReasoningModel
	mainEffort string
	useMain    atomic.Bool
}

// Never restart the approval or replay a partially consumed stream. Both
// attempts pass through normal invocation admission, accounting and deadline.
func (m *guardianEffortModel) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		fallback := m.useMain.Load()
		if !fallback {
			emitted := false
			for event, err := range m.systemAgentReasoningModel.Generate(ctx, req) {
				if !emitted && event == nil && errors.Is(err, model.ErrUnsupportedReasoningEffort) &&
					ctx.Err() == nil && !model.UsesProviderExecutedTools(m.inner, req) &&
					m.useMain.CompareAndSwap(false, true) {
					fallback = true
					break
				}
				emitted = true
				if !yield(event, err) {
					return
				}
			}
		}
		if fallback {
			main := m.systemAgentReasoningModel
			main.effort = m.mainEffort
			main.Generate(ctx, req)(yield)
		}
	}
}
