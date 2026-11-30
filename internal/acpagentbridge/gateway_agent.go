package acpagentbridge

import (
	"context"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/version"
)

type GatewayAgentConfig struct {
	Clients appserver.AppServerClients
	// AuthorizeManagedResume checks the exact native relation for a scoped v2 endpoint.
	AuthorizeManagedResume func(context.Context, string) error
	SystemSessionClient    appserver.SessionClient
	AppName                string
	UserID                 string
	WorkspaceKey           string
	WorkspaceCWD           string
	SlashResultFormatter   SlashResultFormatter
}

// NewGatewayAgent constructs the product ACP surface exclusively from typed
// AppServer clients. Direct Runtime, Session service, and surface-provider
// injection remain available only to the lower-level bridge conformance API.
func NewGatewayAgent(cfg GatewayAgentConfig) (*RuntimeAgent, error) {
	if err := cfg.Clients.Validate(); err != nil {
		return nil, err
	}
	clients := cfg.Clients
	systemSessionClient := cfg.SystemSessionClient
	if systemSessionClient == nil {
		systemSessionClient = clients.Sessions
	}
	return New(Config{
		SessionClient:        clients.Sessions,
		ConfigurationClient:  clients.Configuration,
		PresentationClient:   clients.Presentation,
		PromptRouterFactory:  newGatewayPromptRouterFactory(clients, systemSessionClient),
		SlashResultFormatter: cfg.SlashResultFormatter,
		TaskStreamClient:     clients.Tasks,
		SubagentInputClient:  clients.SubagentInputs,
		AppName:              firstNonEmptyGatewayValue(cfg.AppName, "caelis"),
		UserID:               firstNonEmptyGatewayValue(cfg.UserID, "local-user"),
		WorkspaceKey:         cfg.WorkspaceKey,
		WorkspaceCWD:         cfg.WorkspaceCWD,
		AgentInfo:            &acpsdk.Implementation{Name: cfg.AppName, Version: version.String()},
	})
}

func firstNonEmptyGatewayValue(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
