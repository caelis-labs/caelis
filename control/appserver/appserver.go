package appserver

import (
	"errors"
	"fmt"

	"github.com/caelis-labs/caelis/control/appserver/taskstream"
	"github.com/caelis-labs/caelis/control/collaboration"
)

// AppServerServices is the complete transport-neutral product capability set
// exposed by an AppServer. Presentation surfaces bind a principal once and
// consume AppServerClients; they do not assemble individual Control services.
type AppServerServices struct {
	Shell          *ShellService
	Experimental   *ExperimentalService
	Operations     OperationService
	SubagentInputs *SubagentInputService
	UIPreferences  *UIPreferencesService
	// Collaboration is the source-bound Agent mailbox surface.
	Collaboration *collaboration.Service
	Sessions      Service
	Participants  ParticipantService
	Status        StatusService
	Configuration ConfigurationService
	Agents        AgentService
	// SessionProfiles supplies the common admission and lifecycle owner to
	// embedded and HTTP adapters.
	SessionProfiles *SessionProfileService
	Completion      CompletionService
	Plugins         PluginService
	Presentation    PresentationService
	Terminal        TerminalService
	Tasks           taskstream.Service
}

// Validate rejects partial AppServer assemblies. A transport adapter may use a
// smaller service directly in focused tests, but a product AppServer is one
// coherent surface boundary.
func (s AppServerServices) Validate() error {
	if s.SubagentInputs == nil || s.UIPreferences == nil {
		return errors.New("controlclient: subagent input and UI preferences services are required")
	}
	required := []struct {
		name  string
		value any
	}{
		{name: "Session", value: s.Sessions},
		{name: "participant", value: s.Participants},
		{name: "status", value: s.Status},
		{name: "configuration", value: s.Configuration},
		{name: "Agent", value: s.Agents},
		{name: "completion", value: s.Completion},
		{name: "plugin", value: s.Plugins},
		{name: "presentation", value: s.Presentation},
		{name: "terminal", value: s.Terminal},
		{name: "Task observation", value: s.Tasks},
	}
	for _, item := range required {
		if item.value == nil {
			return fmt.Errorf("controlclient: %s AppServer service is required", item.name)
		}
	}
	return nil
}

// AppServerClients is the principal-bound capability set consumed by a
// presentation surface. Embedded and HTTP transports implement these same
// interfaces.
type AppServerClients struct {
	Shell          ShellClient
	Experimental   ExperimentalClient
	Operations     OperationClient
	SubagentInputs SubagentInputClient
	UIPreferences  UIPreferencesClient
	Sessions       SessionClient
	Participants   ParticipantClient
	Status         StatusClient
	Configuration  ConfigurationClient
	Agents         AgentClient
	Completion     CompletionClient
	Plugins        PluginClient
	Presentation   PresentationClient
	Terminal       TerminalClient
	Tasks          taskstream.Client
}

// BindAppServerClients binds one trusted principal to a complete AppServer.
func BindAppServerClients(services AppServerServices, principal Principal) (AppServerClients, error) {
	if err := services.Validate(); err != nil {
		return AppServerClients{}, err
	}
	sessions, err := BindSessionClient(services.Sessions, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	bound := sessions.(*boundSessionClient)
	if services.SessionProfiles != nil {
		bound.capabilities = append(bound.capabilities, services.SessionProfiles.Capabilities()...)
		bound.capabilities = append(bound.capabilities, CapabilityTerminalObservation, CapabilityTerminalWait, CapabilityTerminalControl)
	}
	participants, err := BindParticipantClient(services.Participants, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	status, err := BindStatusClient(services.Status, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	configuration, err := BindConfigurationClient(services.Configuration, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	bound.capabilities = append(bound.capabilities, CapabilityDeleteModels, CapabilityChatGPTSignIn)
	agents, err := BindAgentClient(services.Agents, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	completion, err := BindCompletionClient(services.Completion, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	plugins, err := BindPluginClient(services.Plugins, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	presentation, err := BindPresentationClient(services.Presentation, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	terminal, err := BindTerminalClient(services.Terminal, principal)
	if err != nil {
		return AppServerClients{}, err
	}
	tasks, err := taskstream.BindClient(services.Tasks, taskstream.Principal{
		ID: principal.ID, Roles: append([]string(nil), principal.Roles...),
	})
	if err != nil {
		return AppServerClients{}, err
	}
	principal.Roles = append([]string(nil), principal.Roles...)
	clients := AppServerClients{
		SubagentInputs: &boundSubagentInputClient{service: services.SubagentInputs, principal: principal},
		UIPreferences:  &boundUIPreferencesClient{service: services.UIPreferences, principal: principal},
		Sessions:       sessions, Participants: participants, Status: status,
		Configuration: configuration, Agents: agents, Completion: completion, Plugins: plugins,
		Presentation: presentation, Terminal: terminal, Tasks: tasks,
	}
	if services.Shell != nil {
		clients.Shell = &boundShellClient{service: services.Shell, principal: principal}
		bound.capabilities = append(bound.capabilities, CapabilityShellExecution)
	}
	if services.Experimental != nil {
		clients.Experimental = &boundExperimentalClient{service: services.Experimental, principal: principal}
		bound.capabilities = append(bound.capabilities, CapabilityExperimental)
	}
	if services.Operations != nil {
		clients.Operations = &boundOperationClient{service: services.Operations, principal: principal}
	}
	if err := clients.Validate(); err != nil {
		return AppServerClients{}, err
	}
	return clients, nil
}

// Validate rejects a partial presentation client facade.
func (c AppServerClients) Validate() error {
	if c.SubagentInputs == nil || c.UIPreferences == nil || c.Sessions == nil || c.Participants == nil || c.Status == nil || c.Configuration == nil ||
		c.Agents == nil || c.Completion == nil || c.Plugins == nil || c.Presentation == nil || c.Terminal == nil || c.Tasks == nil {
		return errors.New("controlclient: complete AppServer clients are required")
	}
	return nil
}
