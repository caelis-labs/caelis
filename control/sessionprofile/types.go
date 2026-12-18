// Package sessionprofile owns explicit Session profiles, callback receipts and
// immutable resources. Host authentication and command admission remain with
// appserver; execution and transcript facts remain with the Session Runtime.
package sessionprofile

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
)

// Capability identifies explicit Session profile support in Host discovery.
const Capability = "session-profiles-v1"

// StateKey is the retained storage marker for explicit profiles. Its spelling
// preserves existing Sessions; it is not an authentication or protocol scope.
const StateKey = "control_application_v1"

// CreationDigestMetadataKey ties immutable creation evidence to the native
// Session. Keep its stored spelling for recovery of original create receipts.
const CreationDigestMetadataKey = "application_creation_digest"

// Scope is the authenticated native owner, never request-body authority.
type Scope struct {
	PrincipalID string `json:"principal_id"`
}

// PrincipalScope uses the same Host identity for every Surface.
func PrincipalScope(principal string) Scope { return Scope{PrincipalID: principal} }

// Profile is a complete execution snapshot. Binding.Profile is the immutable
// creation snapshot; Configuration.Profile is the revisioned desired snapshot.
type Profile struct {
	Version         string `json:"version"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	ServiceTier     string `json:"service_tier,omitempty"`
	// ToolsVersion and Tools preserve old profile and operation-receipt identities.
	// New profiles use an empty catalog; a configuration patch can clear an old one.
	ToolsVersion string           `json:"tools_version"`
	Tools        []ToolDefinition `json:"tools,omitempty"`
	NativeTools  []string         `json:"native_tools,omitempty"`
	// ToolSets selects the model's optional tool sets. Nil uses the execution defaults.
	ToolSets   []ToolSet   `json:"tool_sets,omitempty"`
	MCPServers []MCPServer `json:"mcp_servers,omitempty"`
	// SkillDirs adds Skill roots and directories of Skills to default discovery.
	SkillDirs []string `json:"skill_dirs,omitempty"`
	// SkillRoots carries legacy exact roots for existing profiles and clients.
	// New requests use SkillDirs.
	SkillRoots  []string    `json:"skill_roots,omitempty"`
	Plugins     []Plugin    `json:"plugins,omitempty"`
	Execution   string      `json:"execution"` // tools-only or workspace-write
	Inherit     Inheritance `json:"inherit"`
	Workspace   Workspace   `json:"workspace,omitempty"`
	Permissions Permissions `json:"permissions,omitempty"`
	// ExecutionConfig is creation-bound process configuration, independent of
	// workspace permissions and the revisioned model/tool configuration.
	ExecutionConfig *sandbox.ExecutionConfig `json:"execution_config,omitempty"`
	// Reviewer is an explicit, creation-bound automatic reviewer. It never
	// inherits the Host's Guardian binding or another Session's model.
	Reviewer *Reviewer `json:"reviewer,omitempty"`
}

// MarshalJSON preserves explicit empty selections in storage and readback.
func (p Profile) MarshalJSON() ([]byte, error) {
	type alias Profile
	var native *[]string
	if p.NativeTools != nil {
		native = &p.NativeTools
	}
	var toolSets *[]ToolSet
	if p.ToolSets != nil {
		toolSets = &p.ToolSets
	}
	var workspace *Workspace
	if p.Workspace.CWD != "" || len(p.Workspace.Access) != 0 {
		workspace = &p.Workspace
	}
	var permissions *Permissions
	if p.Permissions != (Permissions{}) {
		permissions = &p.Permissions
	}
	return json.Marshal(struct {
		alias
		NativeTools *[]string    `json:"native_tools,omitempty"`
		Workspace   *Workspace   `json:"workspace,omitempty"`
		Permissions *Permissions `json:"permissions,omitempty"`
		ToolSets    *[]ToolSet   `json:"tool_sets,omitempty"`
	}{alias: alias(p), NativeTools: native, Workspace: workspace, Permissions: permissions, ToolSets: toolSets})
}

// UnmarshalJSON rejects null selections, which would otherwise enable defaults.
func (p *Profile) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return ErrInvalid
	}
	for _, field := range []string{"native_tools", "tool_sets", "mcp_servers", "skill_dirs", "skill_roots", "plugins"} {
		if string(fields[field]) == "null" {
			return ErrInvalid
		}
	}
	type alias Profile
	var stored struct {
		alias
		// Historical bindings, configurations and operation results may contain
		// this retired field. It has no runtime or readback representation.
		LegacyInstructions json.RawMessage `json:"instructions"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		return err
	}
	*p = Profile(stored.alias)
	return nil
}

// RequestConfiguration identifies the latest request admitted under a revision.
type RequestConfiguration struct {
	Revision  uint64 `json:"revision"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id"`
	// JobID is present for idle compaction requests, whose TurnID is empty.
	JobID           string `json:"job_id,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	ServiceTier     string `json:"service_tier,omitempty"`
	ToolsVersion    string `json:"tools_version,omitempty"`
}

// Configuration is the revisioned desired execution snapshot, independently of
// the immutable creation Binding and independently of admitted request history.
type Configuration struct {
	SessionID   string                `json:"session_id"`
	Revision    uint64                `json:"revision"`
	Profile     Profile               `json:"profile"`
	LastRequest *RequestConfiguration `json:"last_request,omitempty"`
	// Native is present instead of Profile for an ordinary native Session.
	// It owns only explicit plugin selection; native execution still samples
	// the existing Host and Session authorities.
	Native *NativeConfiguration `json:"native,omitempty"`
}

// NativeConfiguration holds the optional plugin override of an ordinary Session.
// Absent Plugins inherits Host plugins; a present empty array suppresses them.
// Models, Team, tools, sandbox and permissions are never copied into this record.
type NativeConfiguration struct {
	Plugins *[]Plugin `json:"plugins,omitempty"`
}

// MarshalJSON preserves the existing explicit-profile wire bytes while ordinary
// Sessions expose their narrow native selector without a fictitious Profile.
func (c Configuration) MarshalJSON() ([]byte, error) {
	type alias Configuration
	if c.Native == nil {
		return json.Marshal(alias(c))
	}
	return json.Marshal(struct {
		SessionID string               `json:"session_id"`
		Revision  uint64               `json:"revision"`
		Native    *NativeConfiguration `json:"native"`
	}{c.SessionID, c.Revision, c.Native})
}

// UnmarshalJSON rejects ambiguous assembly kinds instead of silently applying
// one authority's fields to another Session kind.
func (c *Configuration) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return ErrInvalid
	}
	if native, present := fields["native"]; present {
		if _, profile := fields["profile"]; profile || string(native) == "null" {
			return ErrInvalid
		}
	} else if _, profile := fields["profile"]; !profile {
		return ErrInvalid
	}
	type alias Configuration
	var value alias
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*c = Configuration(value)
	c.Profile.dropRetiredToolSets()
	return nil
}

// ConfigurationPatch changes only present hot-config fields. Nil preserves the
// previous field; explicit JSON null is invalid. Empty tool lists clear catalogs.
type ConfigurationPatch struct {
	Model           *string           `json:"model,omitempty"`
	ReasoningEffort *string           `json:"reasoning_effort,omitempty"`
	ServiceTier     *string           `json:"service_tier,omitempty"`
	ToolsVersion    *string           `json:"tools_version,omitempty"`
	Tools           *[]ToolDefinition `json:"tools,omitempty"`
	NativeTools     *[]string         `json:"native_tools,omitempty"`
	ToolSets        *[]ToolSet        `json:"tool_sets,omitempty"`
	MCPServers      *[]MCPServer      `json:"mcp_servers,omitempty"`
	SkillDirs       *[]string         `json:"skill_dirs,omitempty"`
	// SkillRoots carries legacy exact-root updates. New requests use SkillDirs.
	SkillRoots *[]string `json:"skill_roots,omitempty"`
	Plugins    *[]Plugin `json:"plugins,omitempty"`
}

// UnmarshalJSON rejects null fields rather than treating them as absence.
func (p *ConfigurationPatch) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return ErrInvalid
	}
	for key, value := range fields {
		switch key {
		case "model", "reasoning_effort", "service_tier", "tools_version", "tools", "native_tools", "tool_sets", "mcp_servers", "skill_dirs", "skill_roots", "plugins":
		default:
			return ErrInvalid
		}
		if string(value) == "null" {
			return ErrInvalid
		}
	}
	type alias ConfigurationPatch
	var result alias
	if err := json.Unmarshal(data, &result); err != nil {
		return ErrInvalid
	}
	*p = ConfigurationPatch(result)
	return nil
}

// Plugin selects one externally owned immutable native package for this Session.
// Core derives identity, policy and Skills from its manifest. Optional MCPServers
// select Host-owned stdio proxies for named package servers; they carry no trust
// flags or credentials. Selection never installs or changes Host registrations.
type Plugin struct {
	Root       string      `json:"root"`
	MCPServers []MCPServer `json:"mcp_servers,omitempty"`
}

// MCPServer is an already authorized application service. Credentials and
// package installation remain with the application; Core stores only this
// connection/launch declaration with the revisioned Session profile.
type MCPServer struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"` // stdio, streamable_http, or sse
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	WorkDir   string   `json:"work_dir,omitempty"`
	URL       string   `json:"url,omitempty"`
	// SourceConsents apply only to explicit services in this Session.
	SourceConsents []MCPSourceConsent `json:"source_consents,omitempty"`
}

// UnmarshalJSON rejects undeclared launch and connection fields. In particular,
// applications cannot pass credential headers or environment values through a
// profile field that Core would persist without a private-secret contract.
func (s *MCPServer) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || string(fields["source_consents"]) == "null" {
		return ErrInvalid
	}
	type alias MCPServer
	var value alias
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	*s = MCPServer(value)
	return nil
}

// UpdateConfigurationRequest atomically commits a compare-and-swap update and
// immutable operation receipt. Retries with the same ID return the original result.
type UpdateConfigurationRequest struct {
	OperationID                   string             `json:"operation_id"`
	ExpectedConfigurationRevision uint64             `json:"expected_configuration_revision"`
	Patch                         ConfigurationPatch `json:"patch"`
}

// Workspace selects a persistent application working directory and additional
// access directories. Empty CWD selects the allocated Session workspace;
// directory selection never enables context inheritance.
type Workspace struct {
	CWD    string            `json:"cwd,omitempty"`
	Access []WorkspaceAccess `json:"access,omitempty"`
}

// WorkspaceAccess names an additional directory. Read-only grants no write
// access; ordinary workspace-write permits ambient filesystem reads, so this
// is not a hard read-isolation boundary.
type WorkspaceAccess struct {
	Path string `json:"path"`
	Mode string `json:"mode"` // read-only or read-write
}

// Permissions selects native policy and approval behavior independently of
// model/instruction/tool settings. Empty values default to workspace-write
// policy and manual approval.
type Permissions struct {
	Mode         string `json:"mode,omitempty"`
	ApprovalMode string `json:"approval_mode,omitempty"`
}

// Inheritance retains the original wire fields for persisted profiles and
// operation receipts. MCP and Skills are always discovered by Core.
type Inheritance struct {
	CWDInstructions bool `json:"cwd_instructions"`
	// Deprecated: Core always adds the Host and trusted workspace MCP configuration.
	MCP bool `json:"mcp"`
	// Deprecated: Core always adds the Host and workspace Skill discovery directories.
	Skills bool `json:"skills"`
	// Deprecated: Core Memory is retired. Retained for wire compatibility; must be false.
	WorkspaceMemory bool `json:"workspace_memory"`
}

// ToolDefinition preserves the original definition in a legacy callback catalog.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	// ApprovalPolicy records the historical dispatch policy.
	ApprovalPolicy string `json:"approval_policy,omitempty"`
	// ResultFormat records the original result encoding.
	ResultFormat string         `json:"result_format,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
}

// Binding is the immutable, server-created ownership record for a native Session.
type Binding struct {
	Scope
	SessionID        string         `json:"session_id"`
	Profile          Profile        `json:"profile"`
	CreationDigest   string         `json:"creation_digest"`
	CreationRevision *uint64        `json:"creation_revision,omitempty"`
	Archived         bool           `json:"archived"`
	Child            *ChildRelation `json:"child,omitempty"`
}

// UnmarshalJSON reads historical creation records without changing their digest.
func (b *Binding) UnmarshalJSON(raw []byte) error {
	type alias Binding
	var value alias
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*b = Binding(value)
	b.Profile.dropRetiredToolSets()
	return nil
}

// Only stored bindings and configuration snapshots can predate native file
// delivery. Keep an explicit empty selection until those records age out.
func (p *Profile) dropRetiredToolSets() {
	p.ToolSets = slices.DeleteFunc(p.ToolSets, func(set ToolSet) bool { return set == "artifacts" })
}

// ChildRelation is a Host-admitted profile child, never caller-selected
// authority. Source retains the original parent admission across recovery.
type ChildRelation struct {
	RootSessionID   string `json:"root_session_id"`
	ParentSessionID string `json:"parent_session_id"`
	ParentTaskID    string `json:"parent_task_id,omitempty"`
	Source          Source `json:"source"`
}

// Source distinguishes user input, non-authorizing evidence, and admitted
// background work. AuthorizedSource is copied from a durable grant by Control,
// never from a caller-supplied prompt or model-generated summary.
type Source struct {
	Kind             string `json:"kind"` // user, application_summary, external_material, authorized_background
	OperationID      string `json:"operation_id"`
	GrantID          string `json:"grant_id,omitempty"`
	AuthorizedSource string `json:"authorized_source,omitempty"`
}

// CallContext records the original Runtime provenance of a historical call.
type CallContext struct {
	Scope
	SessionID             string `json:"session_id"`
	TurnID                string `json:"turn_id"`
	ItemID                string `json:"item_id"`
	CallID                string `json:"call_id"`
	ToolsVersion          string `json:"tools_version"`
	ConfigurationRevision uint64 `json:"configuration_revision"`
	Source                Source `json:"source"`
}

// Call is a historical receipt. Incomplete effects settle on Host startup as
// cancelled (unclaimed) or unknown (claimed).
type Call struct {
	// ID is the durable callback receipt address, independent of provider CallID reuse.
	ID string `json:"id"`
	CallContext
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	State     string          `json:"state"` // pending, claimed, completed, cancelled, unknown
	Result    *CallResult     `json:"result,omitempty"`
}

// CallResult reports an application's knowledge of its effect, not inferred prose.
type CallResult struct {
	Outcome string          `json:"outcome"` // succeeded, failed, unknown
	Content json.RawMessage `json:"content"`
	// ResultFormat and Content preserve the historical encoding and payload.
	ResultFormat string `json:"result_format,omitempty"`
	// StructuredContent preserves absent versus empty objects and decodes JSON
	// numbers as json.Number so the durable receipt does not round integers.
	StructuredContent map[string]any `json:"structuredContent,omitzero"`
}

// Resource is an immutable owned byte snapshot, independent of worker paths.
type Resource struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	// ExpiresAt bounds new byte reads, not the historical snapshots already
	// delivered to a model. Absence retains permanent baseline artifacts.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}
