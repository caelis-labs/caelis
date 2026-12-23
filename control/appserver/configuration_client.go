package appserver

import (
	"context"
	"errors"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/workspacetrust"
)

type SessionModeRequest struct {
	WriteBase
	Mode string `json:"mode"`
}

// SessionModelRequest selects one model and reasoning effort for exactly one
// Session. It never changes the Host default model.
type SessionModelRequest struct {
	WriteBase
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	FastMode        bool   `json:"fast_mode,omitempty"`
	// Clear removes the Session override when no provider model remains.
	// Model, ReasoningEffort, and FastMode must be empty when Clear is true.
	Clear bool `json:"clear,omitempty"`
}

// SessionControllerModeRequest selects either a legacy mode or an advertised
// config option on the current external controller. The controller epoch is
// mandatory and exact. Older Hosts reject option writes without Mode.
type SessionControllerModeRequest struct {
	WriteBase
	Mode     string `json:"mode,omitempty"`
	ConfigID string `json:"config_id,omitempty"`
	Value    string `json:"value,omitempty"`
}

// SessionPresentationModeRequest selects one app-owned ACP presentation mode.
// It is distinct from the approval-routing mode above.
type SessionPresentationModeRequest struct {
	WriteBase
	Mode string `json:"mode"`
}

// SessionPresentationConfigRequest selects one app-owned ACP configuration
// option. Product presentation configuration is currently select/string-only.
type SessionPresentationConfigRequest struct {
	WriteBase
	ConfigID string `json:"config_id"`
	Value    string `json:"value"`
}

// CapabilityChatGPTSignIn advertises authentication before ChatGPT model discovery.
const CapabilityChatGPTSignIn = "chatgpt-sign-in-v1"

// ConnectModelRequest either prepares ChatGPT credentials for the picker or
// connects the selected models. AuthenticateOnly leaves the Host revision intact.
type ConnectModelRequest struct {
	WriteBase
	Config           ConnectConfig `json:"config"`
	AuthenticateOnly bool          `json:"authenticate_only,omitempty"`
}

type UseModelRequest struct {
	WriteBase
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	FastMode        bool   `json:"fast_mode,omitempty"`
}

type DeleteModelRequest struct {
	WriteBase
	Model string `json:"model"`
}

// CapabilityDeleteModels advertises atomic removal of mixed Host model profiles.
const CapabilityDeleteModels = "delete-models-v1"

// DeleteModelsRequest removes the selected stable model profile IDs in a single
// Host configuration revision. ACP connections remain available for re-add.
type DeleteModelsRequest struct {
	WriteBase
	ProfileIDs []string `json:"profile_ids"`
}

type SandboxRequest struct {
	WriteBase
	Backend string `json:"backend,omitempty"`
	// RepairWorkspace selects a workspace for this Host-scoped operation.
	RepairSessionID string                `json:"repair_session_id,omitempty"`
	RepairWorkspace *session.WorkspaceRef `json:"repair_workspace,omitempty"`
}

// WorkspaceTrustRequest persists one explicit trust decision for a canonical
// workspace. The decision affects later Runtime assemblies, never a live one.
type WorkspaceTrustRequest struct {
	WriteBase
	WorkspaceKey string               `json:"workspace_key"`
	CWD          string               `json:"cwd"`
	TrustLevel   workspacetrust.Level `json:"trust_level"`
}

// ConfigurationService owns typed AppServer configuration operations. It is a
// transport contract; model, sandbox, and Session policy semantics remain with
// their existing Control owners.
type ConfigurationService interface {
	ConfigureSessionMode(context.Context, Principal, SessionModeRequest) (CommandResult, error)
	UseSessionModel(context.Context, Principal, SessionModelRequest) (CommandResult, error)
	ConfigureSessionControllerMode(context.Context, Principal, SessionControllerModeRequest) (CommandResult, error)
	ConfigureSessionPresentationMode(context.Context, Principal, SessionPresentationModeRequest) (CommandResult, error)
	ConfigureSessionPresentation(context.Context, Principal, SessionPresentationConfigRequest) (CommandResult, error)
	ConnectModel(context.Context, Principal, ConnectModelRequest) (CommandResult, error)
	UseModel(context.Context, Principal, UseModelRequest) (CommandResult, error)
	DeleteModel(context.Context, Principal, DeleteModelRequest) (CommandResult, error)
	DeleteModels(context.Context, Principal, DeleteModelsRequest) (CommandResult, error)
	SetWorkspaceTrust(context.Context, Principal, WorkspaceTrustRequest) (CommandResult, error)
	SetSandboxBackend(context.Context, Principal, SandboxRequest) (CommandResult, error)
	PrepareSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	RepairSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	ResetSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	RefreshSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
}

// ConfigurationCommandService is the principal-aware configuration mutation
// capability implemented by the shared Control command executor. It remains
// separate from the Session CommandClient surface while reusing the same
// durable operation ledger.
type ConfigurationCommandService interface {
	ConfigureSessionMode(context.Context, Principal, SessionModeRequest) (CommandResult, error)
	UseSessionModel(context.Context, Principal, SessionModelRequest) (CommandResult, error)
	ConfigureSessionControllerMode(context.Context, Principal, SessionControllerModeRequest) (CommandResult, error)
	ConfigureSessionPresentationMode(context.Context, Principal, SessionPresentationModeRequest) (CommandResult, error)
	ConfigureSessionPresentation(context.Context, Principal, SessionPresentationConfigRequest) (CommandResult, error)
	ConnectModel(context.Context, Principal, ConnectModelRequest) (CommandResult, error)
	UseModel(context.Context, Principal, UseModelRequest) (CommandResult, error)
	DeleteModel(context.Context, Principal, DeleteModelRequest) (CommandResult, error)
	DeleteModels(context.Context, Principal, DeleteModelsRequest) (CommandResult, error)
	SetWorkspaceTrust(context.Context, Principal, WorkspaceTrustRequest) (CommandResult, error)
	SetSandboxBackend(context.Context, Principal, SandboxRequest) (CommandResult, error)
	PrepareSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	RepairSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	ResetSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
	RefreshSandbox(context.Context, Principal, SandboxRequest) (CommandResult, error)
}

type ConfigurationClient interface {
	ConfigureSessionMode(context.Context, SessionModeRequest) (CommandResult, error)
	UseSessionModel(context.Context, SessionModelRequest) (CommandResult, error)
	ConfigureSessionControllerMode(context.Context, SessionControllerModeRequest) (CommandResult, error)
	ConfigureSessionPresentationMode(context.Context, SessionPresentationModeRequest) (CommandResult, error)
	ConfigureSessionPresentation(context.Context, SessionPresentationConfigRequest) (CommandResult, error)
	ConnectModel(context.Context, ConnectModelRequest) (CommandResult, error)
	UseModel(context.Context, UseModelRequest) (CommandResult, error)
	DeleteModel(context.Context, DeleteModelRequest) (CommandResult, error)
	DeleteModels(context.Context, DeleteModelsRequest) (CommandResult, error)
	SetWorkspaceTrust(context.Context, WorkspaceTrustRequest) (CommandResult, error)
	SetSandboxBackend(context.Context, SandboxRequest) (CommandResult, error)
	PrepareSandbox(context.Context, SandboxRequest) (CommandResult, error)
	RepairSandbox(context.Context, SandboxRequest) (CommandResult, error)
	ResetSandbox(context.Context, SandboxRequest) (CommandResult, error)
	RefreshSandbox(context.Context, SandboxRequest) (CommandResult, error)
}

type boundConfigurationClient struct {
	service   ConfigurationService
	principal Principal
}

func BindConfigurationClient(service ConfigurationService, principal Principal) (ConfigurationClient, error) {
	if service == nil {
		return nil, errors.New("controlclient: configuration service is required")
	}
	principal.ID = strings.TrimSpace(principal.ID)
	if principal.ID == "" {
		return nil, errors.New("controlclient: principal ID is required")
	}
	principal.Roles = append([]string(nil), principal.Roles...)
	return &boundConfigurationClient{service: service, principal: principal}, nil
}

func (c *boundConfigurationClient) boundPrincipal() Principal {
	principal := c.principal
	principal.Roles = append([]string(nil), principal.Roles...)
	return principal
}

func (c *boundConfigurationClient) ConfigureSessionMode(ctx context.Context, req SessionModeRequest) (CommandResult, error) {
	return c.service.ConfigureSessionMode(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) UseSessionModel(ctx context.Context, req SessionModelRequest) (CommandResult, error) {
	return c.service.UseSessionModel(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) ConfigureSessionControllerMode(ctx context.Context, req SessionControllerModeRequest) (CommandResult, error) {
	return c.service.ConfigureSessionControllerMode(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) ConfigureSessionPresentationMode(ctx context.Context, req SessionPresentationModeRequest) (CommandResult, error) {
	return c.service.ConfigureSessionPresentationMode(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) ConfigureSessionPresentation(ctx context.Context, req SessionPresentationConfigRequest) (CommandResult, error) {
	return c.service.ConfigureSessionPresentation(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) ConnectModel(ctx context.Context, req ConnectModelRequest) (CommandResult, error) {
	return c.service.ConnectModel(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) UseModel(ctx context.Context, req UseModelRequest) (CommandResult, error) {
	return c.service.UseModel(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) DeleteModel(ctx context.Context, req DeleteModelRequest) (CommandResult, error) {
	return c.service.DeleteModel(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) DeleteModels(ctx context.Context, req DeleteModelsRequest) (CommandResult, error) {
	return c.service.DeleteModels(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) SetWorkspaceTrust(ctx context.Context, req WorkspaceTrustRequest) (CommandResult, error) {
	return c.service.SetWorkspaceTrust(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) SetSandboxBackend(ctx context.Context, req SandboxRequest) (CommandResult, error) {
	return c.service.SetSandboxBackend(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) PrepareSandbox(ctx context.Context, req SandboxRequest) (CommandResult, error) {
	return c.service.PrepareSandbox(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) RepairSandbox(ctx context.Context, req SandboxRequest) (CommandResult, error) {
	return c.service.RepairSandbox(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) ResetSandbox(ctx context.Context, req SandboxRequest) (CommandResult, error) {
	return c.service.ResetSandbox(ctx, c.boundPrincipal(), req)
}
func (c *boundConfigurationClient) RefreshSandbox(ctx context.Context, req SandboxRequest) (CommandResult, error) {
	return c.service.RefreshSandbox(ctx, c.boundPrincipal(), req)
}

var _ ConfigurationClient = (*boundConfigurationClient)(nil)
