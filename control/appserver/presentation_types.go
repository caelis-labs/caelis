package appserver

import (
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/agents"
)

// ResumeCandidate is the product-owned Session list projection rendered by
// presentation clients.
type ResumeCandidate struct {
	Running   bool      `json:"running,omitempty"`
	SessionID string    `json:"session_id"`
	Title     string    `json:"title,omitempty"`
	Prompt    string    `json:"prompt,omitempty"`
	Model     string    `json:"model,omitempty"`
	Workspace string    `json:"workspace,omitempty"`
	Age       string    `json:"age,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type CompletionCandidate struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Path    string `json:"path,omitempty"`
}

type SlashArgCandidate struct {
	Value                 string `json:"value"`
	Display               string `json:"display,omitempty"`
	Detail                string `json:"detail,omitempty"`
	NoAuth                bool   `json:"no_auth,omitempty"`
	ModelMetadataComplete bool   `json:"model_metadata_complete,omitempty"`
	ModelImageInputKnown  bool   `json:"model_image_input_known,omitempty"`
	// ModelConfigID is the durable provider model config ID behind a "model"
	// candidate. Value stays the user-facing public selector, which is not a
	// durable identifier; clients persisting a selection submit ModelConfigID
	// instead. It is empty for ACP and other non-provider candidates.
	ModelConfigID  string          `json:"model_config_id,omitempty"`
	ModelSelection *ModelSelection `json:"model_selection,omitempty"`
	// RuntimeSetup identifies an ACP installation or manual-setup action.
	RuntimeSetup *agents.RuntimeSetup `json:"runtime_setup,omitempty"`
}

// ModelSelection projects the configured capabilities and initial selection of
// a model picker. Current identifies the effective Host or Session choice by
// identity, independently of the candidate's display label. Clients stage
// changes locally and submit only on confirmation.
type ModelSelection struct {
	Efforts             []string `json:"efforts"`
	Effort              string   `json:"effort"`
	FastSupported       bool     `json:"fast_supported,omitempty"`
	Fast                bool     `json:"fast,omitempty"`
	Current             bool     `json:"current,omitempty"`
	ContextWindowTokens int      `json:"context_window_tokens,omitempty"`
}

// SkillResolveResult distinguishes a canonical skill match from an ambiguous
// set of candidates. An empty result means the reference was not found.
type SkillResolveResult struct {
	Canonical string   `json:"canonical,omitempty"`
	Matches   []string `json:"matches,omitempty"`
}

type AgentCandidate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type AgentParticipantSnapshot struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Role      string `json:"role,omitempty"`
	Source    string `json:"source,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

type AgentStatusSnapshot struct {
	SessionID                 string                     `json:"session_id,omitempty"`
	ControllerKind            string                     `json:"controller_kind,omitempty"`
	ControllerLabel           string                     `json:"controller_label,omitempty"`
	ControllerEpoch           string                     `json:"controller_epoch,omitempty"`
	ControllerModel           string                     `json:"controller_model,omitempty"`
	ControllerReasoningEffort string                     `json:"controller_reasoning_effort,omitempty"`
	ControllerConfigOptions   []PresentationConfigOption `json:"controller_config_options,omitempty"`
	ControllerLegacyMode      *PresentationModeState     `json:"controller_legacy_mode,omitempty"`
	ControllerCommandDetails  map[string]string          `json:"controller_command_details,omitempty"`
	ControllerCommands        []string                   `json:"controller_commands,omitempty"`
	ControllerModels          []SlashArgCandidate        `json:"controller_models,omitempty"`
	ControllerEfforts         []SlashArgCandidate        `json:"controller_efforts,omitempty"`
	HasActiveTurn             bool                       `json:"has_active_turn,omitempty"`
	ActiveTurnKind            string                     `json:"active_turn_kind,omitempty"`
	AvailableAgents           []AgentCandidate           `json:"available_agents,omitempty"`
	Participants              []AgentParticipantSnapshot `json:"participants,omitempty"`
	DelegatedParticipants     []AgentParticipantSnapshot `json:"delegated_participants,omitempty"`
}

// ConnectConfig is the transport-neutral model provider connection request.
type ConnectConfig struct {
	Provider                       string   `json:"provider"`
	EndpointID                     string   `json:"endpoint_id,omitempty"`
	Model                          string   `json:"model"`
	BaseURL                        string   `json:"base_url,omitempty"`
	TimeoutSeconds                 int      `json:"timeout_seconds,omitempty"`
	StreamFirstEventTimeoutSeconds int      `json:"stream_first_event_timeout_seconds,omitempty"`
	APIKey                         string   `json:"api_key,omitempty"`
	AuthType                       string   `json:"auth_type,omitempty"`
	ContextWindowTokens            int      `json:"context_window_tokens,omitempty"`
	MaxOutputTokens                int      `json:"max_output_tokens,omitempty"`
	ReasoningEffort                string   `json:"reasoning_effort,omitempty"`
	ReasoningLevels                []string `json:"reasoning_levels,omitempty"`
	ImageInput                     *bool    `json:"image_input,omitempty"`
}

// MCPServerSnapshot keeps connection state separate from catalog refresh health.
type MCPServerSnapshot struct {
	Refreshing    bool                `json:"refreshing"`
	Stale         bool                `json:"stale"`
	RefreshFailed bool                `json:"refresh_failed"`
	Name          string              `json:"name"`
	Status        string              `json:"status"`
	Tools         []string            `json:"tools,omitempty"`
	ToolDetails   []mcp.MCPToolDetail `json:"tool_details,omitempty"`
	Warning       string              `json:"warning,omitempty"`
}

type PluginSnapshot struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Version     string              `json:"version"`
	Description string              `json:"description"`
	Root        string              `json:"root"`
	Enabled     bool                `json:"enabled"`
	Skills      []string            `json:"skills"`
	Hooks       []string            `json:"hooks"`
	Agents      []string            `json:"agents,omitempty"`
	MCPServers  []MCPServerSnapshot `json:"mcp_servers,omitempty"`
	Status      string              `json:"status"`
	Warning     string              `json:"warning,omitempty"`
}

type MarketplaceSnapshot struct {
	Name                              string   `json:"name"`
	Description                       string   `json:"description,omitempty"`
	Owner                             string   `json:"owner,omitempty"`
	Source                            string   `json:"source,omitempty"`
	Root                              string   `json:"root,omitempty"`
	Version                           string   `json:"version,omitempty"`
	PluginRoot                        string   `json:"plugin_root,omitempty"`
	AllowCrossMarketplaceDependencies []string `json:"allow_cross_marketplace_dependencies,omitempty"`
	PluginCount                       int      `json:"plugin_count,omitempty"`
}
