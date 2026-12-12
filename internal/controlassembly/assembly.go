package controlassembly

import (
	"context"
	"maps"
	"strings"

	acp "github.com/caelis-labs/acp-go-sdk"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/modelconfig"
)

const (
	// StateCurrentModeID is the durable session-state key for the selected app-owned mode.
	StateCurrentModeID = "plugin.current_mode_id"
	// StateCurrentConfigValues is the durable session-state key for selected app-owned config values.
	StateCurrentConfigValues = "plugin.current_config_values"
)

// AgentConfig is an ACP declaration with Host-bound activation capabilities.
// Credentials and MCPGrant are ephemeral; they must never enter persisted config.
type AgentConfig struct {
	// MCPServers are activation-scoped caller-provided tool connections.
	MCPServers []acp.McpServer
	// SessionSetupCurrent fences Host-owned setup across profile revisions.
	SessionSetupCurrent func(context.Context) (bool, error)
	// MCPGrant is the Host-owned lifetime of injected collaboration authority.
	MCPGrant interface {
		Bind(string) error
		Close()
		Valid() bool
	}
	// BuiltinRuntime is bound by Host assembly, never external ACP metadata.
	BuiltinRuntime bool
	// StableACP preserves an existing Host-owned ACP v1 connection contract.
	StableACP   bool
	Name        string
	Description string
	// SystemSceneID marks a Host-owned scene without overloading the child
	// process environment.
	SystemSceneID string
	// HostedAdapterID identifies a logical Host-managed endpoint. When set,
	// Command, Args, Env, and WorkDir must remain empty and are resolved only at
	// each process launch boundary.
	HostedAdapterID string
	Command         string
	Args            []string
	Env             map[string]string
	WorkDir         string
	Authentication  controlagents.Authentication
	SessionOptions  controlagents.SessionOptions
	// PinnedModel carries one Control-resolved provider configuration for a
	// built-in child. It never crosses ACP or process boundaries; the owning
	// Host consumes it through the in-process child Session preparation hook.
	PinnedModel *modelconfig.Config
}

// PinnedModelImageInput projects the frozen native model's declared input
// capability. Unknown remains unknown; it grants no tool or Session authority.
func (c AgentConfig) PinnedModelImageInput() *bool {
	if c.PinnedModel == nil {
		return nil
	}
	return modelconfig.ModelImageInput(*c.PinnedModel)
}

// SkillBundle is one pure skill-bundle declaration resolved by the app layer.
// The runtime does not discover or scan skills itself; it only consumes the
// resolved bundle metadata.
type SkillBundle struct {
	Plugin    string
	Namespace string
	Root      string
	Disabled  []string
}

// RuntimeOverrides describes pure runtime-facing effects contributed by one
// selected mode or config option.
type RuntimeOverrides struct {
	PolicyMode      string                `json:"policy_mode,omitempty"`
	SystemPrompt    string                `json:"system_prompt,omitempty"`
	Reasoning       model.ReasoningConfig `json:"reasoning,omitempty"`
	ExtraReadRoots  []string              `json:"extra_read_roots,omitempty"`
	ExtraWriteRoots []string              `json:"extra_write_roots,omitempty"`
}

// ModeConfig is one pure app-owned session mode declaration.
type ModeConfig struct {
	ID          string
	Name        string
	Description string
	Runtime     RuntimeOverrides
}

// ConfigSelectOption is one pure app-owned config option choice.
type ConfigSelectOption struct {
	Value       string
	Name        string
	Description string
	Runtime     RuntimeOverrides
}

// ConfigOption is one pure app-owned Session config declaration. It models only
// select-style options.
type ConfigOption struct {
	ID           string
	Name         string
	Description  string
	Category     string
	DefaultValue string
	Options      []ConfigSelectOption
}

// ResolvedAssembly is the app-owned, pure-data assembly result consumed by the
// runtime.
type ResolvedAssembly struct {
	Agents  []AgentConfig
	Skills  []SkillBundle
	Modes   []ModeConfig
	Configs []ConfigOption
}

// CloneAgentConfig returns one detached copy of the config.
func CloneAgentConfig(in AgentConfig) AgentConfig {
	out := in
	out.SystemSceneID = strings.TrimSpace(in.SystemSceneID)
	out.HostedAdapterID = strings.ToLower(strings.TrimSpace(in.HostedAdapterID))
	if len(in.Args) > 0 {
		out.Args = append([]string(nil), in.Args...)
	}
	out.Env = maps.Clone(in.Env)
	out.Authentication = controlagents.NormalizeAuthentication(in.Authentication)
	out.SessionOptions = controlagents.NormalizeSessionOptions(in.SessionOptions)
	if in.PinnedModel != nil {
		pinned := modelconfig.NormalizeConfig(*in.PinnedModel)
		out.PinnedModel = &pinned
	}
	return out
}

// CloneSkillBundle returns one detached copy of the bundle.
func CloneSkillBundle(in SkillBundle) SkillBundle {
	out := in
	if len(in.Disabled) > 0 {
		out.Disabled = append([]string(nil), in.Disabled...)
	}
	return out
}

// CloneModeConfig returns one detached copy of the mode config.
func CloneModeConfig(in ModeConfig) ModeConfig {
	out := in
	out.Runtime = CloneRuntimeOverrides(in.Runtime)
	return out
}

// CloneConfigSelectOption returns one detached copy of the select option.
func CloneConfigSelectOption(in ConfigSelectOption) ConfigSelectOption {
	out := in
	out.Runtime = CloneRuntimeOverrides(in.Runtime)
	return out
}

// CloneRuntimeOverrides returns one detached copy of the overrides.
func CloneRuntimeOverrides(in RuntimeOverrides) RuntimeOverrides {
	out := in
	if len(in.ExtraReadRoots) > 0 {
		out.ExtraReadRoots = append([]string(nil), in.ExtraReadRoots...)
	}
	if len(in.ExtraWriteRoots) > 0 {
		out.ExtraWriteRoots = append([]string(nil), in.ExtraWriteRoots...)
	}
	return out
}

// ApplyRuntimeOverrides merges one selected assembly option into runtime-facing
// Agent metadata. Callers apply mode first and config selections in declaration
// order so later, more specific selections replace scalar values.
func ApplyRuntimeOverrides(metadata map[string]any, overrides RuntimeOverrides) {
	if metadata == nil {
		return
	}
	if profile := policyapi.NormalizeProfileName(overrides.PolicyMode); profile != "" {
		metadata[policyapi.MetadataPolicyProfile] = profile
		delete(metadata, policyapi.MetadataLegacyPolicyMode)
	}
	if trimmed := strings.TrimSpace(overrides.SystemPrompt); trimmed != "" {
		metadata["system_prompt"] = trimmed
	}
	if trimmed := strings.TrimSpace(overrides.Reasoning.Effort); trimmed != "" {
		metadata["reasoning_effort"] = trimmed
	}
	if overrides.Reasoning.BudgetTokens > 0 {
		metadata["reasoning_budget_tokens"] = overrides.Reasoning.BudgetTokens
	}
	if len(overrides.ExtraReadRoots) > 0 {
		metadata[policyapi.MetadataExtraReadRoots] = mergeStringSliceMetadata(metadata[policyapi.MetadataExtraReadRoots], overrides.ExtraReadRoots)
	}
	if len(overrides.ExtraWriteRoots) > 0 {
		metadata[policyapi.MetadataWritableRoots] = mergeStringSliceMetadata(metadata[policyapi.MetadataWritableRoots], overrides.ExtraWriteRoots)
	}
}

func mergeStringSliceMetadata(existing any, values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	appendOne := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	switch typed := existing.(type) {
	case []string:
		for _, one := range typed {
			appendOne(one)
		}
	case []any:
		for _, one := range typed {
			text, _ := one.(string)
			appendOne(text)
		}
	}
	for _, one := range values {
		appendOne(one)
	}
	return out
}

// CloneConfigOption returns one detached copy of the config option.
func CloneConfigOption(in ConfigOption) ConfigOption {
	out := in
	if len(in.Options) > 0 {
		out.Options = make([]ConfigSelectOption, 0, len(in.Options))
		for _, one := range in.Options {
			out.Options = append(out.Options, CloneConfigSelectOption(one))
		}
	}
	return out
}

// CurrentModeID returns the selected mode id from one session state snapshot.
func CurrentModeID(state map[string]any) string {
	value, _ := state[StateCurrentModeID].(string)
	return strings.TrimSpace(value)
}

// CurrentConfigValues returns the selected config values from one session state snapshot.
func CurrentConfigValues(state map[string]any) map[string]string {
	switch typed := state[StateCurrentConfigValues].(type) {
	case map[string]string:
		return maps.Clone(typed)
	case map[string]any:
		out := map[string]string{}
		for key, value := range typed {
			text, _ := value.(string)
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				out[strings.TrimSpace(key)] = trimmed
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return nil
	}
}

// SetCurrentModeID returns one detached state snapshot with the selected mode updated.
func SetCurrentModeID(state map[string]any, modeID string) map[string]any {
	out := session.CloneState(state)
	if out == nil {
		out = map[string]any{}
	}
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		delete(out, StateCurrentModeID)
		return out
	}
	out[StateCurrentModeID] = modeID
	return out
}

// SetCurrentConfigValue returns one detached state snapshot with one selected config value updated.
func SetCurrentConfigValue(state map[string]any, configID string, value string) map[string]any {
	out := session.CloneState(state)
	if out == nil {
		out = map[string]any{}
	}
	configID = strings.TrimSpace(configID)
	value = strings.TrimSpace(value)
	current := CurrentConfigValues(out)
	if current == nil {
		current = map[string]string{}
	}
	if configID == "" {
		return out
	}
	if value == "" {
		delete(current, configID)
	} else {
		current[configID] = value
	}
	if len(current) == 0 {
		delete(out, StateCurrentConfigValues)
		return out
	}
	next := map[string]any{}
	for key, one := range current {
		next[key] = one
	}
	out[StateCurrentConfigValues] = next
	return out
}

// DefaultModeID selects the declared default, then the first named mode.
func DefaultModeID(modes []ModeConfig) string {
	for _, one := range modes {
		if strings.EqualFold(strings.TrimSpace(one.ID), "default") {
			return strings.TrimSpace(one.ID)
		}
	}
	for _, one := range modes {
		if trimmed := strings.TrimSpace(one.ID); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// SelectedOption resolves saved state against the current declaration.
// A removed value falls back to the declared default, then the first named
// choice. Explicit writes use LookupConfigSelectOption and reject unknowns.
func (c ConfigOption) SelectedOption(value string) (ConfigSelectOption, bool) {
	for _, candidate := range []string{strings.TrimSpace(value), strings.TrimSpace(c.DefaultValue)} {
		if candidate == "" {
			continue
		}
		if option, ok := c.LookupOption(candidate); ok {
			return option, true
		}
	}
	for _, option := range c.Options {
		if strings.TrimSpace(option.Value) != "" {
			return CloneConfigSelectOption(option), true
		}
	}
	return ConfigSelectOption{}, false
}

// LookupMode returns one declared mode by id.
func LookupMode(assembly ResolvedAssembly, modeID string) (ModeConfig, bool) {
	modeID = strings.TrimSpace(modeID)
	for _, one := range assembly.Modes {
		if strings.TrimSpace(one.ID) == modeID {
			return CloneModeConfig(one), true
		}
	}
	return ModeConfig{}, false
}

// LookupOption matches an explicit choice without falling back to a default.
func (c ConfigOption) LookupOption(value string) (ConfigSelectOption, bool) {
	value = strings.TrimSpace(value)
	for _, one := range c.Options {
		if strings.TrimSpace(one.Value) == value {
			return CloneConfigSelectOption(one), true
		}
	}
	return ConfigSelectOption{}, false
}

// LookupConfigSelectOption returns one declared select option by config id and value.
func LookupConfigSelectOption(assembly ResolvedAssembly, configID string, value string) (ConfigSelectOption, bool) {
	configID = strings.TrimSpace(configID)
	for _, cfg := range assembly.Configs {
		if strings.TrimSpace(cfg.ID) == configID {
			return cfg.LookupOption(value)
		}
	}
	return ConfigSelectOption{}, false
}

// CloneResolvedAssembly returns one detached copy of the assembly.
func CloneResolvedAssembly(in ResolvedAssembly) ResolvedAssembly {
	out := ResolvedAssembly{}
	if len(in.Agents) > 0 {
		out.Agents = make([]AgentConfig, 0, len(in.Agents))
		for _, one := range in.Agents {
			out.Agents = append(out.Agents, CloneAgentConfig(one))
		}
	}
	if len(in.Skills) > 0 {
		out.Skills = make([]SkillBundle, 0, len(in.Skills))
		for _, one := range in.Skills {
			out.Skills = append(out.Skills, CloneSkillBundle(one))
		}
	}
	if len(in.Modes) > 0 {
		out.Modes = make([]ModeConfig, 0, len(in.Modes))
		for _, one := range in.Modes {
			out.Modes = append(out.Modes, CloneModeConfig(one))
		}
	}
	if len(in.Configs) > 0 {
		out.Configs = make([]ConfigOption, 0, len(in.Configs))
		for _, one := range in.Configs {
			out.Configs = append(out.Configs, CloneConfigOption(one))
		}
	}
	return out
}
