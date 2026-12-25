package configstore

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/agentregistry"
	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/experimental"
	"github.com/caelis-labs/caelis/control/mcpconfig"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/control/toolpolicy"
	"github.com/caelis-labs/caelis/control/uipreferences"
	"github.com/caelis-labs/caelis/control/workspacetrust"
)

// SchemaVersionV2 is the first AppConfig schema with one ModelProfile catalog
// and one handle-binding table.
const SchemaVersionV2 = 2

// AppConfig is the current persisted application configuration. Retired roster,
// delegation, and system-Agent fields exist only in the private legacy wire
// document used by the one-way migration.
type AppConfig struct {
	PolicyRules           []toolpolicy.Rule           `json:"policy_rules,omitempty"`
	Experimental          experimental.Values         `json:"experimental,omitempty"`
	UI                    uipreferences.Preferences   `json:"ui,omitzero"`
	SchemaVersion         int                         `json:"schema_version"`
	ConfigurationRevision uint64                      `json:"configuration_revision,omitempty"`
	Models                PersistedModelConfig        `json:"models,omitempty"`
	ExternalAgents        controlagents.Configuration `json:"external_agents,omitempty"`
	ModelProfiles         modelprofile.Configuration  `json:"model_profiles,omitempty"`
	AgentBindings         agentbinding.Configuration  `json:"agent_bindings,omitempty"`
	Sandbox               SandboxConfig               `json:"sandbox,omitempty"`
	Runtime               RuntimeConfig               `json:"runtime,omitempty"`
	Plugins               []PluginConfig              `json:"plugins,omitempty"`
	PluginMarketplaces    []MarketplaceConfig         `json:"plugin_marketplaces,omitempty"`
	MCPServers            mcpconfig.Servers           `json:"mcp_servers,omitempty"`
	// Memory preserves retired configuration without interpreting or activating it.
	// Remove when the supported configuration floor excludes Memory writers.
	Memory         json.RawMessage              `json:"memory,omitempty"`
	WorkspaceTrust workspacetrust.Configuration `json:"workspace_trust,omitempty"`
}

// Validate checks the current persisted truth without reconstructing legacy
// Agent or binding projections.
func Validate(doc AppConfig) error {
	return validate(doc, true, nil)
}

func validateWithCatalog(doc AppConfig, catalog *modelcatalog.Store) error {
	return validate(doc, true, catalog)
}

// validateForLoad keeps optional, already-persisted MCP entries from making the
// Host unavailable. Identity, trust, and security configuration stay
// strict; new writes still use Validate.
func validateForLoad(doc AppConfig) error {
	return validate(doc, false, nil)
}

func validateForLoadWithCatalog(doc AppConfig, catalog *modelcatalog.Store) error {
	return validate(doc, false, catalog)
}

func validate(doc AppConfig, validateMCP bool, catalog *modelcatalog.Store) error {
	if err := toolpolicy.ValidateRules(doc.PolicyRules); err != nil {
		return fmt.Errorf("gatewayapp: invalid policy rules: %w", err)
	}
	if err := experimental.Validate(doc.Experimental); err != nil {
		return err
	}
	if err := doc.UI.Validate(); err != nil {
		return fmt.Errorf("gatewayapp: invalid UI preferences: %w", err)
	}
	if doc.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("gatewayapp: unsupported AppConfig schema version %d", doc.SchemaVersion)
	}
	if err := rejectPersistedProviderCredentials(doc.Models); err != nil {
		return err
	}
	if err := controlagents.ValidateConfiguration(doc.ExternalAgents); err != nil {
		return fmt.Errorf("gatewayapp: invalid external Agents: %w", err)
	}
	agentByConnection := make(map[string]string, len(doc.ExternalAgents.Agents))
	for _, agent := range controlagents.ListAgents(doc.ExternalAgents) {
		if !agentregistry.ExternalAgentNameAllowed(agent.ID) {
			return fmt.Errorf("gatewayapp: external Agent %q conflicts with a product command or system Agent", agent.ID)
		}
		connectionID := strings.TrimSpace(agent.ConnectionID)
		if connectionID == "" {
			return fmt.Errorf("gatewayapp: external Agent %q must reference an ACP connection", agent.ID)
		}
		if previous := agentByConnection[connectionID]; previous != "" {
			return fmt.Errorf("gatewayapp: ACP connection %q has multiple Agent identities %q and %q", connectionID, previous, agent.ID)
		}
		agentByConnection[connectionID] = agent.ID
	}
	if err := modelprofile.ValidateConfiguration(doc.ModelProfiles); err != nil {
		return fmt.Errorf("gatewayapp: invalid model profiles: %w", err)
	}
	if err := agentbinding.ValidateConfiguration(doc.AgentBindings, doc.ModelProfiles); err != nil {
		return fmt.Errorf("gatewayapp: invalid Agent bindings: %w", err)
	}
	if validateMCP {
		if err := mcpconfig.Validate(doc.MCPServers); err != nil {
			return fmt.Errorf("gatewayapp: invalid MCP servers: %w", err)
		}
	}
	if err := workspacetrust.Validate(doc.WorkspaceTrust); err != nil {
		return fmt.Errorf("gatewayapp: invalid workspace trust: %w", err)
	}

	endpointsByID := make(map[string]modelconfig.ProviderEndpointConfig, len(doc.Models.ProviderEndpoints))
	for _, raw := range doc.Models.ProviderEndpoints {
		endpoint := modelconfig.NormalizeProviderEndpoint(raw)
		if endpoint.ID == "" || endpoint.Provider == "" {
			return fmt.Errorf("gatewayapp: provider endpoint requires an ID and provider")
		}
		if _, exists := endpointsByID[endpoint.ID]; exists {
			return fmt.Errorf("gatewayapp: duplicate provider endpoint %q", endpoint.ID)
		}
		endpointsByID[endpoint.ID] = endpoint
	}
	modelConfigs := make(map[string]modelconfig.Config, len(doc.Models.Configs))
	for _, raw := range doc.Models.Configs {
		endpointID := strings.ToLower(strings.TrimSpace(raw.ProviderEndpointID))
		if endpoint, ok := endpointsByID[endpointID]; ok {
			merged := modelconfig.MergeConfigProviderEndpointWithCatalog(catalog, raw, endpoint)
			if merged.ID == "" || strings.TrimSpace(merged.Model) == "" {
				return fmt.Errorf("gatewayapp: provider model requires an ID and model")
			}
			if _, exists := modelConfigs[merged.ID]; exists {
				return fmt.Errorf("gatewayapp: duplicate provider model %q", merged.ID)
			}
			modelConfigs[merged.ID] = merged
			continue
		}
		configured := modelconfig.NormalizeConfigWithCatalog(catalog, raw)
		if configured.ID == "" || strings.TrimSpace(configured.Model) == "" {
			return fmt.Errorf("gatewayapp: provider model requires an ID and model")
		}
		if _, exists := modelConfigs[configured.ID]; exists {
			return fmt.Errorf("gatewayapp: duplicate provider model %q", configured.ID)
		}
		endpoint, ok := endpointsByID[configured.ProviderEndpointID]
		if !ok {
			return fmt.Errorf(
				"gatewayapp: provider model %q references unknown provider endpoint %q",
				configured.ID,
				configured.ProviderEndpointID,
			)
		}
		modelConfigs[configured.ID] = modelconfig.MergeConfigProviderEndpointWithCatalog(catalog, raw, endpoint)
	}
	if strings.TrimSpace(doc.Models.DefaultID) != "" || strings.TrimSpace(doc.Models.DefaultAlias) != "" {
		return fmt.Errorf("gatewayapp: model default must use ModelProfiles.default_profile_id")
	}
	profiles := modelprofile.NormalizeConfiguration(doc.ModelProfiles)
	for _, profile := range profiles.Profiles {
		switch profile.Kind() {
		case modelprofile.BackendProvider:
			if _, ok := modelConfigs[profile.Backend.Provider.ModelConfigID]; !ok {
				return fmt.Errorf("gatewayapp: provider profile %q references unknown model %q", profile.ID, profile.Backend.Provider.ModelConfigID)
			}
		case modelprofile.BackendACP:
			if _, ok := controlagents.LookupAgent(doc.ExternalAgents, profile.Backend.ACP.AgentID); !ok {
				return fmt.Errorf("gatewayapp: ACP profile %q references unknown external Agent %q", profile.ID, profile.Backend.ACP.AgentID)
			}
		}
	}
	if profiles.DefaultFastMode {
		profile, _ := modelprofile.Lookup(profiles, profiles.DefaultProfileID)
		supported := profile.SupportsFast()
		if profile.Backend.Provider != nil {
			supported = modelconfig.SupportsSpeedModeWithCatalog(catalog, modelConfigs[profile.Backend.Provider.ModelConfigID], "fast")
		}
		if !supported {
			return fmt.Errorf("gatewayapp: default model profile %q does not support fast mode", profiles.DefaultProfileID)
		}
	}
	return nil
}

// Normalize returns a detached deterministic current document after its raw
// current-schema record identities have been checked for conflicts.
func Normalize(doc AppConfig) AppConfig {
	return NormalizeWithCatalog(doc, nil)
}

// NormalizeWithCatalog normalizes doc using an optional offline catalog store
// so omitted capabilities and limits restore from local models.dev cache before
// falling back to built-in defaults.
func NormalizeWithCatalog(doc AppConfig, catalog *modelcatalog.Store) AppConfig {
	doc.SchemaVersion = SchemaVersionV2
	doc = promoteLegacyModelDefault(doc)
	doc.Models = normalizePersistedModelsForSaveWithCatalog(doc.Models, catalog)
	doc.ExternalAgents = controlagents.NormalizeConfiguration(doc.ExternalAgents)
	doc.ModelProfiles = modelprofile.NormalizeConfiguration(doc.ModelProfiles)
	refreshProviderProfiles(&doc, catalog)
	doc.AgentBindings = agentbinding.NormalizeConfiguration(doc.AgentBindings)
	for i, binding := range doc.AgentBindings.Bindings {
		doc.AgentBindings.Bindings[i] = agentbinding.WithGuardianDefault(binding, doc.ModelProfiles)
	}
	removeRetiredACPConnection(&doc)
	doc.Sandbox = NormalizeSandboxConfig(doc.Sandbox)
	// An unavailable backend saved by an older Host uses platform auto-selection.
	// Its helper executable belongs to the retired backend.
	if _, err := NormalizeBackend(doc.Sandbox.RequestedType); err != nil {
		doc.Sandbox.RequestedType = "auto"
		doc.Sandbox.HelperPath = ""
	}
	doc.Runtime = NormalizeRuntimeConfig(doc.Runtime)
	doc.Plugins = plugin.DedupeConfigs(doc.Plugins)
	doc.PluginMarketplaces = plugin.DedupeMarketplaceConfigs(doc.PluginMarketplaces)
	doc.MCPServers = mcpconfig.Normalize(doc.MCPServers)
	doc.Memory = append(json.RawMessage(nil), doc.Memory...)
	doc.WorkspaceTrust = workspacetrust.Normalize(doc.WorkspaceTrust)
	return doc
}

func promoteLegacyModelDefault(doc AppConfig) AppConfig {
	profileID := modelprofile.NormalizeID(doc.ModelProfiles.DefaultProfileID)
	if profileID != "" && modelcatalog.NormalizeReasoningEffort(doc.ModelProfiles.DefaultEffort) != "" {
		doc.Models.DefaultAlias = ""
		doc.Models.DefaultID = ""
		return doc
	}

	defaultRef := strings.ToLower(strings.TrimSpace(doc.Models.DefaultID))
	if defaultRef == "" {
		defaultRef = strings.ToLower(strings.TrimSpace(doc.Models.DefaultAlias))
	}
	if defaultRef == "" {
		return doc
	}
	if profileID == "" {
		for _, raw := range doc.Models.Configs {
			configured := modelconfig.NormalizeConfig(raw)
			if defaultRef == configured.ID || defaultRef == configured.Alias {
				profileID = modelprofile.BuildProviderID(configured.ID)
				break
			}
		}
	}
	profile, ok := modelprofile.Lookup(doc.ModelProfiles, profileID)
	if !ok {
		return doc
	}
	effort := ""
	if profile.Backend.Provider != nil {
		for _, raw := range doc.Models.Configs {
			configured := modelconfig.NormalizeConfig(raw)
			if configured.ID != profile.Backend.Provider.ModelConfigID {
				continue
			}
			candidate := modelcatalog.NormalizeReasoningEffort(configured.ReasoningEffort)
			if candidate != "" && profile.SupportsEffort(candidate) {
				effort = candidate
			}
			break
		}
	}
	next, err := modelprofile.SelectDefault(doc.ModelProfiles, profileID, effort)
	if err != nil {
		return doc
	}
	doc.ModelProfiles = next
	doc.Models.DefaultAlias = ""
	doc.Models.DefaultID = ""
	return doc
}

// validateCurrentRecordIdentities rejects collisions that the deterministic
// normalizers would otherwise resolve by keeping the first record. Full
// semantic validation still runs after normalization so current callers may
// use supported canonicalization such as provider-endpoint extraction.
func validateCurrentRecordIdentities(doc AppConfig) error {
	if err := rejectPersistedProviderCredentials(doc.Models); err != nil {
		return err
	}

	endpointsByID := make(map[string]modelconfig.ProviderEndpointConfig, len(doc.Models.ProviderEndpoints))
	for _, raw := range doc.Models.ProviderEndpoints {
		endpoint := modelconfig.SanitizePersistedProviderEndpoint(raw)
		if endpoint.ID == "" {
			continue
		}
		if _, exists := endpointsByID[endpoint.ID]; exists {
			return fmt.Errorf("gatewayapp: duplicate provider endpoint %q", endpoint.ID)
		}
		endpointsByID[endpoint.ID] = endpoint
	}
	modelIDs := make(map[string]struct{}, len(doc.Models.Configs))
	for _, raw := range doc.Models.Configs {
		configured := modelconfig.NormalizeConfig(raw)
		id := configured.ID
		if id != "" && recordIdentityExists(modelIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate provider model %q", id)
		}
		if !modelconfig.ConfigCarriesProviderEndpointFields(raw) {
			continue
		}
		endpoint := modelconfig.SanitizePersistedProviderEndpoint(modelconfig.ProviderEndpointFromConfig(raw))
		if endpoint.ID == "" {
			continue
		}
		if previous, ok := endpointsByID[endpoint.ID]; ok && !reflect.DeepEqual(previous, endpoint) {
			return fmt.Errorf("gatewayapp: provider model %q conflicts with provider endpoint %q", id, endpoint.ID)
		}
		endpointsByID[endpoint.ID] = endpoint
	}

	connectionIDs := make(map[string]struct{}, len(doc.ExternalAgents.Connections))
	for _, raw := range doc.ExternalAgents.Connections {
		id := controlagents.NormalizeConnection(raw).ID
		if id != "" && recordIdentityExists(connectionIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate ACP connection %q", id)
		}
	}
	agentIDs := make(map[string]struct{}, len(doc.ExternalAgents.Agents))
	for _, raw := range doc.ExternalAgents.Agents {
		id := controlagents.NormalizeAgent(raw).ID
		if id != "" && recordIdentityExists(agentIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate external Agent %q", id)
		}
	}
	discoveryIDs := make(map[string]struct{}, len(doc.ExternalAgents.Discoveries))
	for _, raw := range doc.ExternalAgents.Discoveries {
		discovery := controlagents.NormalizeDiscoverySnapshot(raw)
		id := strings.Join([]string{
			discovery.ConnectionID,
			discovery.LaunchFingerprint,
			discovery.CWD,
			discovery.SelectedModelID,
		}, "\x00")
		if discovery.ConnectionID != "" && recordIdentityExists(discoveryIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate ACP discovery for connection %q", discovery.ConnectionID)
		}
	}

	profileIDs := make(map[string]struct{}, len(doc.ModelProfiles.Profiles))
	for _, raw := range doc.ModelProfiles.Profiles {
		id := modelprofile.NormalizeID(raw.ID)
		if id != "" && recordIdentityExists(profileIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate model profile %q", id)
		}
	}
	bindingHandles := make(map[string]struct{}, len(doc.AgentBindings.Bindings))
	for _, raw := range doc.AgentBindings.Bindings {
		handle := string(agentbinding.NormalizeHandle(raw.Handle))
		if agentbinding.IsRetired(raw.Handle) {
			continue
		}
		if handle != "" && recordIdentityExists(bindingHandles, handle) {
			return fmt.Errorf("gatewayapp: duplicate Agent binding for handle %q", handle)
		}
	}
	if err := agentbinding.ValidateRoles(doc.AgentBindings.Roles); err != nil {
		return fmt.Errorf("gatewayapp: invalid Agent bindings: %w", err)
	}
	if err := agentbinding.ValidateBindingSets(doc.AgentBindings.Sets); err != nil {
		return fmt.Errorf("gatewayapp: invalid Agent bindings: %w", err)
	}

	pluginIDs := make(map[string]struct{}, len(doc.Plugins))
	for _, raw := range doc.Plugins {
		id := strings.ToLower(strings.TrimSpace(plugin.NormalizeConfig(raw).ID))
		if id != "" && recordIdentityExists(pluginIDs, id) {
			return fmt.Errorf("gatewayapp: duplicate plugin %q", id)
		}
	}
	marketplaceNames := make(map[string]struct{}, len(doc.PluginMarketplaces))
	for _, raw := range doc.PluginMarketplaces {
		name := strings.ToLower(strings.TrimSpace(plugin.NormalizeMarketplaceConfig(raw).Name))
		if name != "" && recordIdentityExists(marketplaceNames, name) {
			return fmt.Errorf("gatewayapp: duplicate plugin marketplace %q", name)
		}
	}
	if err := mcpconfig.ValidateIdentities(doc.MCPServers); err != nil {
		return fmt.Errorf("gatewayapp: invalid MCP servers: %w", err)
	}
	if err := workspacetrust.ValidateIdentities(doc.WorkspaceTrust); err != nil {
		return fmt.Errorf("gatewayapp: invalid workspace trust: %w", err)
	}
	return nil
}

func recordIdentityExists(seen map[string]struct{}, id string) bool {
	if _, ok := seen[id]; ok {
		return true
	}
	seen[id] = struct{}{}
	return false
}
