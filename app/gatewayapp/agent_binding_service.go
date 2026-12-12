package gatewayapp

import (
	"context"
	"fmt"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

// AgentBindingService projects every configured handle -> ModelProfile +
// effort binding, custom delegation role, and named binding snapshot. Writes
// are owned by the shared recoverable Agent command capability.
type AgentBindingService struct {
	store *configstore.Store
}

// AgentBindings returns the read-only Control-owned Agent binding projection.
func (s *Stack) AgentBindings() AgentBindingService {
	if s == nil {
		return AgentBindingService{}
	}
	return AgentBindingService{store: s.composition.authorities.store}
}

// AgentBindingStatus returns every fixed and custom handle, standard
// ModelProfile, and binding-set status.
func (s AgentBindingService) AgentBindingStatus(ctx context.Context) (agentbinding.Status, error) {
	if s.store == nil {
		return agentbinding.Status{}, fmt.Errorf("gatewayapp: Agent binding configuration is unavailable")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return agentbinding.Status{}, err
		}
	}
	doc, err := s.store.LoadContext(contextOrBackground(ctx))
	if err != nil {
		return agentbinding.Status{}, err
	}
	status := agentBindingStatusFromConfig(doc.AgentBindings, doc.ModelProfiles)
	revision := doc.ConfigurationRevision
	status.ConfigurationRevision = &revision
	return status, nil
}

func agentBindingStatusFromConfig(
	bindings agentbinding.Configuration,
	profiles modelprofile.Configuration,
) agentbinding.Status {
	status := agentbinding.Status{Targets: modelprofile.NormalizeConfiguration(profiles).Profiles}
	for _, definition := range agentbinding.CatalogFor(bindings).Definitions() {
		item := agentbinding.HandleStatus{
			Definition:         definition,
			Binding:            agentbinding.Binding{Handle: definition.Handle},
			EligibleProfileIDs: []string{},
		}
		if definition.Configurable {
			for _, profile := range status.Targets {
				if agentbinding.SupportsProfile(definition.Handle, profile) {
					item.EligibleProfileIDs = append(item.EligibleProfileIDs, profile.ID)
				}
			}
		}
		if binding, ok := agentbinding.Lookup(bindings, definition.Handle); ok {
			item.Binding = binding
			item.Profile, _ = modelprofile.Lookup(profiles, binding.ProfileID)
		}
		status.Handles = append(status.Handles, item)
	}
	status.Sets = agentbinding.BindingSetStatuses(bindings, profiles)
	return status
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
