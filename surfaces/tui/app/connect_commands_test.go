package tuiapp

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/caelis-labs/caelis/control/agentbinding"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

type acpConnectControlStub struct {
	ControlServices
	req controlagents.ConnectRequest
}

type modelConnectControlStub struct {
	ControlServices
	agents        []controlprompt.AgentCandidate
	status        controlprompt.AgentStatusSnapshot
	bindingStatus agentbinding.Status
	connected     controlprompt.ConnectConfig
	deleted       string
}

func (s *modelConnectControlStub) Connect(_ context.Context, config controlprompt.ConnectConfig) (controlstatus.StatusSnapshot, error) {
	s.connected = config
	return controlstatus.StatusSnapshot{ModelStatus: controlstatus.StatusModel{Display: "openai/gpt-5.6"}}, nil
}

func (s *modelConnectControlStub) DeleteModels(_ context.Context, models []string) ([]string, error) {
	s.deleted = strings.Join(models, ",")
	return slices.Clone(models), nil
}

func (*modelConnectControlStub) Status(context.Context) (controlstatus.StatusSnapshot, error) {
	return controlstatus.StatusSnapshot{}, nil
}

func (s *modelConnectControlStub) AgentStatus(context.Context) (controlprompt.AgentStatusSnapshot, error) {
	return s.status, nil
}

func (s *modelConnectControlStub) ListAgents(context.Context, int) ([]controlprompt.AgentCandidate, error) {
	if len(s.agents) > 0 {
		return slices.Clone(s.agents), nil
	}
	return []controlprompt.AgentCandidate{{Name: "sol", Description: "GPT 5.6 Sol"}}, nil
}

func (s *modelConnectControlStub) AgentBindingStatus(context.Context) (agentbinding.Status, error) {
	return s.bindingStatus, nil
}

func (s *modelConnectControlStub) BindAgentBinding(_ context.Context, _ agentbinding.Binding) (agentbinding.Status, error) {
	return s.bindingStatus, nil
}

func (s *modelConnectControlStub) ResetAgentBinding(_ context.Context, _ agentbinding.Handle) (agentbinding.Status, error) {
	return s.bindingStatus, nil
}

func (*modelConnectControlStub) DiscoverACPConnection(context.Context, controlagents.ConnectRequest) (controlagents.DiscoverySnapshot, error) {
	return controlagents.DiscoverySnapshot{}, nil
}

func (*modelConnectControlStub) ConnectACP(context.Context, controlagents.ConnectRequest) (controlagents.ConnectResult, error) {
	return controlagents.ConnectResult{}, nil
}

func (s *acpConnectControlStub) DiscoverACPConnection(_ context.Context, _ controlagents.ConnectRequest) (controlagents.DiscoverySnapshot, error) {
	return controlagents.DiscoverySnapshot{}, nil
}

func (s *acpConnectControlStub) ConnectACP(_ context.Context, req controlagents.ConnectRequest) (controlagents.ConnectResult, error) {
	s.req = req
	return controlagents.ConnectResult{Profiles: []controlagents.ConnectedProfile{{ID: "acp:claude:opus"}}}, nil
}

func TestSlashConnectMapsACPWizardSelectionToConnector(t *testing.T) {
	service := &acpConnectControlStub{}
	payload := buildACPConnectWizardPayload(map[string]string{
		"acp_agent": "custom", "acp_launcher": "command", "acp_command": "claude-agent-acp", "acp_model": `["opus"]`,
	})
	result := slashConnectWithContext(context.Background(), service, service, nil, "acp "+payload)
	if result.Err != nil {
		t.Fatalf("slashConnectWithContext() error = %v", result.Err)
	}
	if !result.SuppressTurnDivider {
		t.Fatalf("slashConnectWithContext() = %#v, want local connect result", result)
	}
	if service.req.AdapterID != "custom" || service.req.Launcher != controlagents.LauncherChoiceCommand || service.req.CommandLine != "claude-agent-acp" {
		t.Fatalf("ConnectACP request = %#v", service.req)
	}
	if service.req.ModelID != "opus" {
		t.Fatalf("ConnectACP model ID = %q", service.req.ModelID)
	}
	if len(service.req.ConfigValues) != 0 {
		t.Fatalf("ConnectACP config values = %#v, want Agent defaults", service.req.ConfigValues)
	}
}

func TestConnectIsHandledAsLocalAppConfiguration(t *testing.T) {
	service := &modelConnectControlStub{}
	result, handled := executeTUIPrivateSlashCommandWithContext(
		context.Background(), service, nil, "connect", "chatgpt gpt-6-sol",
	)
	if !handled {
		t.Fatal("executeTUIPrivateSlashCommandWithContext(connect) was not handled as local App configuration")
	}
	if result.completion.Err != nil {
		t.Fatalf("execute connect error = %v", result.completion.Err)
	}
	if service.connected.Provider != "chatgpt" || service.connected.Model != "gpt-6-sol" {
		t.Fatalf("Connect() config = %#v, want local App model connection", service.connected)
	}
}

func TestSlashConnectModelKeepsUnboundProfilesHiddenWithoutExposingAgentSlash(t *testing.T) {
	service := &modelConnectControlStub{}
	var commands SetCommandsMsg
	var notice SlashNoticeMsg
	result := slashConnectWithContext(context.Background(), service, nil, func(msg tea.Msg) {
		switch update := msg.(type) {
		case SetCommandsMsg:
			commands = update
		case SlashNoticeMsg:
			notice = update
		}
	}, "chatgpt gpt-6-sol")
	if result.Err != nil {
		t.Fatalf("slashConnectWithContext() error = %v", result.Err)
	}
	for _, profile := range []string{"breeze", "orbit", "zenith"} {
		if slices.Contains(commands.Commands, profile) {
			t.Fatalf("refreshed commands = %#v, should hide unbound %s", commands.Commands, profile)
		}
	}
	if slices.Contains(commands.Commands, "sol") {
		t.Fatalf("refreshed commands = %#v, should hide model Agent ID sol", commands.Commands)
	}
	if !strings.Contains(notice.Text, "Connected chatgpt/gpt-6-sol") {
		t.Fatalf("connect notice = %#v, want canonical connected model", notice)
	}
	if notice.Placement != SlashNoticeFeedback {
		t.Fatalf("connect notice placement = %v, want feedback under the command", notice.Placement)
	}
}

func TestAgentSlashCommandsHideRosterAndKeepProfileRunsSessionScoped(t *testing.T) {
	t.Parallel()

	service := &modelConnectControlStub{
		agents: []controlprompt.AgentCandidate{
			{Name: "codex", Description: "Codex ACP Agent"},
			{Name: "claude", Description: "Claude ACP Agent"},
		},
		status: controlprompt.AgentStatusSnapshot{Participants: []controlprompt.AgentParticipantSnapshot{{
			ID: "participant-1", Label: "@lina", AgentName: "codex", Kind: "acp", Role: "sidecar", Source: "slash_profile_breeze",
		}, {
			ID: "reviewer-1", Label: "@maya", AgentName: "reviewer", Kind: "subagent", Role: "sidecar", Source: "slash_review",
		}}},
		bindingStatus: subagentTestStatus(),
	}

	before := appendAgentSlashCommandsWithContext(context.Background(), service, DefaultCommands())
	for _, command := range []string{"orbit", "breeze(lina)", "lina", "reviewer(maya)", "maya"} {
		if !slices.Contains(before, command) {
			t.Fatalf("commands before /new = %#v, want %q", before, command)
		}
	}
	for _, hidden := range []string{"breeze", "zenith"} {
		if slices.Contains(before, hidden) {
			t.Fatalf("commands before /new = %#v, should hide unbound profile %q", before, hidden)
		}
	}
	for _, hidden := range []string{"codex", "claude", "codex(lina)"} {
		if slices.Contains(before, hidden) {
			t.Fatalf("commands before /new = %#v, should hide raw Agent %q", before, hidden)
		}
	}
	details := profileCommandDetailsWithContext(context.Background(), service)
	if details["breeze(lina)"] != "Continue /breeze as lina" {
		t.Fatalf("run command details = %#v", details)
	}
	if details["lina"] != details["breeze(lina)"] || details["maya"] != "Continue /reviewer as maya" {
		t.Fatalf("bare handle details = %#v", details)
	}

	service.status.Participants = nil
	after := appendAgentSlashCommandsWithContext(context.Background(), service, DefaultCommands())
	if !slices.Contains(after, "orbit") {
		t.Fatalf("commands after /new = %#v, want bound Orbit", after)
	}
	for _, hidden := range []string{"breeze", "zenith"} {
		if slices.Contains(after, hidden) {
			t.Fatalf("commands after /new = %#v, should hide unbound profile %q", after, hidden)
		}
	}
	for _, name := range []string{"breeze(lina)", "lina", "reviewer(maya)", "maya"} {
		if slices.Contains(after, name) {
			t.Fatalf("commands after /new = %#v, want prior Session run removed", after)
		}
	}
}

func TestACPControllerHidesCompactFromTUICommands(t *testing.T) {
	t.Parallel()

	service := &modelConnectControlStub{status: controlprompt.AgentStatusSnapshot{ControllerKind: "acp"}}
	commands := appendAgentSlashCommandsWithContext(context.Background(), service, DefaultCommands())
	if slices.Contains(commands, "compact") {
		t.Fatalf("commands = %#v, should hide /compact for external ACP controller", commands)
	}
	if !slices.Contains(commands, "status") || !slices.Contains(commands, "model") {
		t.Fatalf("commands = %#v, want status and model retained", commands)
	}
}

type slashConflictService struct {
	modelConnectControlStub
	effect string
}

func (s *slashConflictService) Submit(_ context.Context, in controlprompt.Submission) (controlprompt.Turn, error) {
	s.effect = "prompt " + in.ExpectedControllerEpoch + " " + in.Text
	return nil, nil
}

func (s *slashConflictService) StartAgentRun(_ context.Context, name, _ string, _ []controlprompt.Attachment) (controlprompt.AgentRunResult, error) {
	s.effect = "start " + name
	return controlprompt.AgentRunResult{}, nil
}

func (s *slashConflictService) ContinueAgentRun(_ context.Context, name, _ string, _ []controlprompt.Attachment) (controlprompt.AgentRunResult, error) {
	s.effect = "continue " + name
	return controlprompt.AgentRunResult{}, nil
}

func (s *slashConflictService) ConfigureControllerOption(_ context.Context, req appserver.SessionControllerModeRequest) (controlprompt.AgentStatusSnapshot, error) {
	s.effect = "config " + req.ExpectedControllerEpoch + " " + req.ConfigID + " " + req.Value
	return s.status, nil
}

func TestTUISlashMenuAndRoutingShareActiveHostConflicts(t *testing.T) {
	s := &slashConflictService{}
	s.bindingStatus = subagentTestStatus()
	s.bindingStatus.Handles = append(s.bindingStatus.Handles, agentbinding.HandleStatus{
		Definition: agentbinding.Definition{Handle: "research", Class: agentbinding.HandleClassDelegation, Configurable: true, Custom: true},
		Binding:    agentbinding.Binding{Handle: "research", ProfileID: "provider:model", Effort: "low"},
	})
	s.status = controlprompt.AgentStatusSnapshot{
		SessionID: "s", ControllerKind: "acp", ControllerEpoch: "epoch",
		ControllerCommands:       []string{"research", "side", "orbit", "breeze", "shared", "breeze(side)"},
		ControllerCommandDetails: map[string]string{"research": "Remote research", "side": "Remote side"},
		ControllerConfigOptions: []appserver.PresentationConfigOption{
			{ID: "research", Name: "Research option", Type: "boolean", CurrentValue: true},
			{ID: "side", Name: "Side option", Type: "boolean", CurrentValue: true},
		},
		Participants: []controlprompt.AgentParticipantSnapshot{
			{Label: "@side", Kind: "acp", Role: "sidecar", Source: "slash_profile_breeze"},
			{Label: "@research", Kind: "acp", Role: "sidecar", Source: "slash_profile_breeze"},
			{Label: "@shared", Kind: "acp", Role: "sidecar", Source: "slash_profile_breeze"},
			{Label: "@shared", Kind: "acp", Role: "sidecar", Source: "slash_profile_orbit"},
			{Label: "@compact", Kind: "acp", Role: "sidecar", Source: "slash_profile_breeze"},
		},
	}
	router := controlprompt.New(controlprompt.RouterConfig{Service: s})
	check := func(cmd, args, want string) {
		t.Helper()
		catalog := agentSlashSnapshot(t.Context(), s, DefaultCommands())
		if !slices.Contains(catalog.Commands, cmd) {
			t.Fatalf("%q missing from menu %v", cmd, catalog.Commands)
		}
		s.effect = ""
		result, err := router.Route(t.Context(), controlprompt.Request{Submission: controlprompt.Submission{Text: "/" + cmd + " " + args}})
		if err != nil || !result.Handled || s.effect != want {
			t.Fatalf("/%s effect = %q, result = %+v, err = %v, want %q", cmd, s.effect, result, err, want)
		}
	}
	check("research", "inspect", "start research")
	check("breeze(research)", "inspect", "continue breeze(research)")
	check("side", "inspect", "continue side")
	check("breeze(side)", "inspect", "continue breeze(side)")
	check("agent:breeze(side)", "inspect", "prompt epoch /breeze(side) inspect")
	check("orbit", "inspect", "start orbit")
	check("breeze", "inspect", "prompt epoch /breeze inspect")
	check("shared", "inspect", "prompt epoch /shared inspect")
	check("agent:orbit", "inspect", "prompt epoch /orbit inspect")
	check("agent:research", "inspect", "prompt epoch /research inspect")
	check("agent:side", "inspect", "prompt epoch /side inspect")
	check("config:research", "true", "config epoch research true")
	check("config:side", "true", "config epoch side true")
	catalog := agentSlashSnapshot(t.Context(), s, DefaultCommands())
	if slices.Contains(catalog.Commands, "compact") || catalog.Details["agent:research"] != "Remote research" || catalog.Details["side"] != "Continue /breeze as side" ||
		catalog.controllerConfig["config:side"].Option.ID != "side" || catalog.controllerConfig["side"].Option.ID != "" {
		t.Fatalf("wrong command or config menu ownership: %+v", catalog)
	}
	s.status.Participants = nil
	s.bindingStatus.Handles = nil
	check("side", "true", "config epoch side true")
	check("research", "true", "config epoch research true")
	check("orbit", "inspect", "prompt epoch /orbit inspect")
	check("breeze(side)", "inspect", "prompt epoch /breeze(side) inspect")
	catalog = agentSlashSnapshot(t.Context(), s, DefaultCommands())
	if slices.Contains(catalog.Commands, "agent:orbit") || slices.Contains(catalog.Commands, "config:research") {
		t.Fatalf("stale Host collisions in menu %v", catalog.Commands)
	}
}
