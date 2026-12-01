package configstore

import (
	"slices"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/agentregistry"
	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

// removeRetiredACPConnection drops obsolete Antigravity launchers and their live
// references from the detached AppConfig. Custom launchers have separate IDs.
func removeRetiredACPConnection(doc *AppConfig) {
	roster := &doc.ExternalAgents
	index := slices.IndexFunc(roster.Connections, agentregistry.IsRetiredAntigravityConnection)
	if index < 0 {
		return
	}
	retired := roster.Connections[index].ID
	roster.Connections = slices.Delete(roster.Connections, index, index+1)
	roster.Discoveries = slices.DeleteFunc(roster.Discoveries, func(discovery agents.DiscoverySnapshot) bool {
		return discovery.ConnectionID == retired
	})
	var retiredAgents []string
	roster.Agents = slices.DeleteFunc(roster.Agents, func(agent agents.Agent) bool {
		if agent.ConnectionID != retired {
			return false
		}
		retiredAgents = append(retiredAgents, agent.ID)
		return true
	})
	if len(retiredAgents) == 0 {
		return
	}
	for _, profile := range doc.ModelProfiles.Profiles {
		if profile.Kind() == modelprofile.BackendACP && slices.Contains(retiredAgents, profile.Backend.ACP.AgentID) {
			doc.ModelProfiles = modelprofile.Remove(doc.ModelProfiles, profile.ID)
			doc.AgentBindings, _ = agentbinding.RemoveProfileBindings(doc.AgentBindings, profile.ID)
		}
	}
}
