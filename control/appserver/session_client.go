package appserver

import (
	"context"
	"errors"
	"slices"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// SessionClient is the principal-bound Control contract consumed by a
// presentation client. Authentication binds the principal before this
// interface; callers cannot choose or forward another principal.
//
// SessionClient covers Session lifecycle, observation, and main-Turn commands.
// Participant execution and Task observation remain separate focused clients;
// the complete AppServer client set provides the same contracts through
// embedded and HTTP transports.
type SessionClient interface {
	Initialize(context.Context) (ServerInfo, error)
	ListSessions(context.Context, ListSessionsRequest) (SessionList, error)
	CreateSession(context.Context, CreateSessionRequest) (CommandResult, error)
	CloseSession(context.Context, CloseSessionRequest) (CommandResult, error)
	InterruptSession(context.Context, SessionInterruptRequest) (CommandResult, error)
	CompactSession(context.Context, CompactSessionRequest) (CommandResult, error)
	InspectSession(context.Context, StateRequest) (SessionState, error)
	Reconnect(context.Context, ReconnectRequest) (ReconnectResult, error)
	Prompt(context.Context, PromptRequest) (CommandResult, error)
	Steer(context.Context, SteerRequest) (CommandResult, error)
	Cancel(context.Context, CancelRequest) (CommandResult, error)
	ResolveApproval(context.Context, ResolveApprovalRequest) (CommandResult, error)
}

type boundSessionClient struct {
	service      Service
	principal    Principal
	capabilities []string
}

// BindSessionClient binds one trusted principal to the in-process Control
// Service and exposes the same client contract as remote transports.
func BindSessionClient(service Service, principal Principal) (SessionClient, error) {
	if service == nil {
		return nil, errors.New("controlclient: service is required")
	}
	principal.ID = strings.TrimSpace(principal.ID)
	if principal.ID == "" {
		return nil, errors.New("controlclient: principal ID is required")
	}
	principal.Roles = append([]string(nil), principal.Roles...)
	return &boundSessionClient{service: service, principal: principal}, nil
}

func (c *boundSessionClient) Initialize(ctx context.Context) (ServerInfo, error) {
	if err := ctx.Err(); err != nil {
		return ServerInfo{}, err
	}
	info := ServerInfo{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		EnvelopeVersion: EnvelopeVersion,
		APIVersion:      HTTPAPIVersion,
		ServerID:        ServerIdentity,
		Capabilities:    append(RequiredManagedHostCapabilities(), CapabilityExecutionConfiguration, CapabilityApprovalSubjects, CapabilityDisplayReplacements, CapabilitySessionInterrupt, CapabilityIdleCommandAdmission),
		Transports:      []string{"embedded"},
	}
	for _, capability := range c.capabilities {
		if !slices.Contains(info.Capabilities, capability) {
			info.Capabilities = append(info.Capabilities, capability)
		}
	}
	if service, ok := c.service.(SessionWorkbenchService); ok && service.HasSessionWorkbench() {
		info.Capabilities = append(info.Capabilities, CapabilitySessionWorkbench)
		if _, ok := service.(SessionPinService); ok {
			info.Capabilities = append(info.Capabilities, CapabilitySessionPins)
		}
	}
	return info, nil
}

func (c *boundSessionClient) ListSessionWorkbench(ctx context.Context, request SessionWorkbenchRequest) (SessionWorkbenchPage, error) {
	service, ok := c.service.(SessionWorkbenchService)
	if !ok {
		return SessionWorkbenchPage{}, errorcode.New(errorcode.Unsupported, "Session workbench unavailable")
	}
	return service.ListSessionWorkbench(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) AcknowledgeSessionRead(ctx context.Context, id string, receipt SessionReadReceipt) error {
	service, ok := c.service.(SessionWorkbenchService)
	if !ok {
		return errorcode.New(errorcode.Unsupported, "Session workbench unavailable")
	}
	return service.AcknowledgeSessionRead(ctx, c.boundPrincipal(), id, receipt)
}

func (c *boundSessionClient) ListSessions(ctx context.Context, request ListSessionsRequest) (SessionList, error) {
	return c.service.ListSessions(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) CreateSession(ctx context.Context, request CreateSessionRequest) (CommandResult, error) {
	return c.service.CreateSession(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) CloseSession(ctx context.Context, request CloseSessionRequest) (CommandResult, error) {
	return c.service.CloseSession(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) InterruptSession(ctx context.Context, request SessionInterruptRequest) (CommandResult, error) {
	return c.service.InterruptSession(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) CompactSession(ctx context.Context, request CompactSessionRequest) (CommandResult, error) {
	return c.service.CompactSession(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) InspectSession(ctx context.Context, request StateRequest) (SessionState, error) {
	return c.service.InspectSession(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) Reconnect(ctx context.Context, request ReconnectRequest) (ReconnectResult, error) {
	return c.service.Reconnect(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) Prompt(ctx context.Context, request PromptRequest) (CommandResult, error) {
	return c.service.Prompt(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) Steer(ctx context.Context, request SteerRequest) (CommandResult, error) {
	return c.service.Steer(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) Cancel(ctx context.Context, request CancelRequest) (CommandResult, error) {
	return c.service.Cancel(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) ResolveApproval(ctx context.Context, request ResolveApprovalRequest) (CommandResult, error) {
	return c.service.ResolveApproval(ctx, c.boundPrincipal(), request)
}

func (c *boundSessionClient) boundPrincipal() Principal {
	principal := c.principal
	principal.Roles = append([]string(nil), principal.Roles...)
	return principal
}

var _ SessionClient = (*boundSessionClient)(nil)
var _ SessionWorkbenchClient = (*boundSessionClient)(nil)
