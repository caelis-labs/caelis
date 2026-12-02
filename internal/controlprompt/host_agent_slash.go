package controlprompt

import (
	"context"
	"slices"

	"github.com/caelis-labs/caelis/control/agentbinding"
	"github.com/caelis-labs/caelis/control/agents"
)

// HostAgentSlashes describes the currently runnable Host roles and addressable
// participants. Both command discovery and dispatch use this projection.
type HostAgentSlashes struct {
	Bound    []agentbinding.HandleStatus
	RunNames []string
	bindings *agentbinding.Status
	fallback agents.NameFilter
}

// ReadHostAgentSlashes reads bindings once and derives run names from the
// caller's Session status. allow is the optional surface's Agent filter.
func ReadHostAgentSlashes(ctx context.Context, service RouterService, status AgentStatusSnapshot, allow agents.NameFilter) HostAgentSlashes {
	host := HostAgentSlashes{RunNames: agents.AppendRunNames(nil, directAgentRuns(status), allow)}
	if bindings, ok := service.(agentbinding.Service); ok {
		if status, err := bindings.AgentBindingStatus(ctx); err == nil {
			filtered := status.Handles[:0:0]
			for _, item := range status.Handles {
				name := string(agentbinding.NormalizeHandle(item.Definition.Handle))
				if (item.Definition.Custom && hostSlash(name)) || (allow != nil && !allow(name)) {
					continue
				}
				filtered = append(filtered, item)
			}
			status.Handles = filtered
			host.bindings = &status
			host.Bound = agentbinding.BoundDirectHandles(status)
		}
	} else {
		// Keep fixed role routing for surfaces without the binding service.
		host.fallback = func(name string) bool {
			return agentbinding.IsDirectRun(agentbinding.Handle(name)) && (allow == nil || allow(name))
		}
	}
	return host
}

func (h HostAgentSlashes) starts(name string) bool {
	if h.fallback != nil && h.fallback(name) {
		return true
	}
	return slices.ContainsFunc(h.Bound, func(handle agentbinding.HandleStatus) bool {
		return string(handle.Definition.Handle) == name
	})
}

func (h HostAgentSlashes) continues(name string) bool {
	return slices.Contains(h.RunNames, name)
}

func (h HostAgentSlashes) reserves(name string) bool {
	return hostSlash(name) || h.starts(name) || h.continues(name)
}

// AppendTo adds the effective Host Agent commands to the surface's core names.
func (h HostAgentSlashes) AppendTo(commands []string) []string {
	if h.bindings != nil {
		commands = agentbinding.ProjectBoundDirectNames(commands, *h.bindings)
	}
	out := append([]string(nil), commands...)
	for _, name := range h.RunNames {
		if !hostSlash(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}
