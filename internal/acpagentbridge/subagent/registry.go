package subagent

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/caelis-labs/caelis/agent-sdk/task"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
)

// AgentConfig aliases the app-owned ACP agent declaration shape used by
// assembly. The runtime path should share this exact data shape between
// subagent and controller wiring.
type AgentConfig = assembly.AgentConfig

type Registry struct {
	mu     sync.RWMutex
	agents map[string]AgentConfig
}

func NewRegistry(configs []AgentConfig) (*Registry, error) {
	out := &Registry{agents: map[string]AgentConfig{}}
	for _, one := range configs {
		if err := out.Register(one); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *Registry) Register(cfg AgentConfig) error {
	cfg = normalizeAgentConfig(cfg)
	if cfg.Name == "" {
		return fmt.Errorf("agent name is required")
	}
	if err := validateAgentEndpoint(cfg); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents[cfg.Name] = cfg
	return nil
}

func (r *Registry) Replace(configs []AgentConfig) error {
	next := make(map[string]AgentConfig, len(configs))
	for _, cfg := range configs {
		cfg = normalizeAgentConfig(cfg)
		if cfg.Name == "" {
			return fmt.Errorf("agent name is required")
		}
		if err := validateAgentEndpoint(cfg); err != nil {
			return err
		}
		next[cfg.Name] = cfg
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents = next
	return nil
}

func (r *Registry) Get(_ context.Context, name string) (task.DelegationAgent, error) {
	cfg, err := r.lookup(name)
	if err != nil {
		return task.DelegationAgent{}, err
	}
	return task.DelegationAgent{Name: cfg.Name, Description: cfg.Description}, nil
}

func (r *Registry) List(context.Context) ([]task.DelegationAgent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]task.DelegationAgent, 0, len(r.agents))
	for _, one := range r.agents {
		out = append(out, task.DelegationAgent{Name: one.Name, Description: one.Description})
	}
	return out, nil
}

func (r *Registry) Resolve(name string) (AgentConfig, error) {
	return r.lookup(name)
}

func (r *Registry) lookup(name string) (AgentConfig, error) {
	if r == nil {
		return AgentConfig{}, fmt.Errorf("agent registry is unavailable")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "self"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	cfg, ok := r.agents[name]
	if !ok {
		return AgentConfig{}, fmt.Errorf("agent %q is not available", name)
	}
	return normalizeAgentConfig(cfg), nil
}

func normalizeAgentConfig(in AgentConfig) AgentConfig {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	out.Description = strings.TrimSpace(in.Description)
	out.SystemSceneID = strings.TrimSpace(in.SystemSceneID)
	out.HostedAdapterID = strings.ToLower(strings.TrimSpace(in.HostedAdapterID))
	out.Command = strings.TrimSpace(in.Command)
	out.WorkDir = strings.TrimSpace(in.WorkDir)
	if len(in.Args) > 0 {
		out.Args = append([]string(nil), in.Args...)
	}
	out.Env = maps.Clone(in.Env)
	out.Authentication = controlagents.NormalizeAuthentication(in.Authentication)
	out.SessionOptions = controlagents.NormalizeSessionOptions(in.SessionOptions)
	if in.PinnedModel != nil {
		pinned := *in.PinnedModel
		pinned.ReasoningLevels = append([]string(nil), in.PinnedModel.ReasoningLevels...)
		if in.PinnedModel.ImageInput != nil {
			imageInput := *in.PinnedModel.ImageInput
			pinned.ImageInput = &imageInput
		}
		if in.PinnedModel.AudioInput != nil {
			audioInput := *in.PinnedModel.AudioInput
			pinned.AudioInput = &audioInput
		}
		out.PinnedModel = &pinned
	}
	return out
}

func validateAgentEndpoint(cfg AgentConfig) error {
	hosted := strings.TrimSpace(cfg.HostedAdapterID) != ""
	executable := strings.TrimSpace(cfg.Command) != ""
	if hosted == executable {
		return fmt.Errorf("agent %q requires exactly one executable or hosted adapter endpoint", cfg.Name)
	}
	if hosted && (len(cfg.Args) != 0 || len(cfg.Env) != 0 || strings.TrimSpace(cfg.WorkDir) != "") {
		return fmt.Errorf("hosted Agent %q cannot retain a process declaration", cfg.Name)
	}
	return nil
}
