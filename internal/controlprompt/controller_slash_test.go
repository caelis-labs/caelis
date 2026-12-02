package controlprompt

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/control/appserver"
)

type configSlashTestService struct {
	fakeService
	configured appserver.SessionControllerModeRequest
	fail       error
}

type failingACPStatusService struct {
	fakeService
	err error
}

func (s *failingACPStatusService) AgentStatus(context.Context) (AgentStatusSnapshot, error) {
	return s.agentStatus, s.err
}

func TestCompactStatusFailureDoesNotSubmitOrCompact(t *testing.T) {
	statusErr := errors.New("controller status unavailable")
	service := &failingACPStatusService{err: statusErr}
	service.agentStatus = AgentStatusSnapshot{
		SessionID: "session", ControllerEpoch: "epoch", ControllerKind: "acp", ControllerCommands: []string{"compact"},
	}
	var beforeCalls int
	router := New(RouterConfig{Service: service})
	route := func(text string) (Result, error) {
		return router.Route(t.Context(), Request{
			Submission:    Submission{Text: text},
			BeforeCommand: func(context.Context) error { beforeCalls++; return nil },
		})
	}
	if _, err := route("/compact"); !errors.Is(err, statusErr) || !strings.Contains(err.Error(), "cannot determine whether to run /compact") ||
		service.compacted || service.submitted.Text != "" || beforeCalls != 0 {
		t.Fatalf("compact error = %v, local=%v, submitted=%+v, hooks=%d", err, service.compacted, service.submitted, beforeCalls)
	}
	if _, err := route("/unknown   verbatim"); err != nil || service.submitted.Text != "/unknown   verbatim" || service.submitted.ExpectedControllerEpoch != "" {
		t.Fatalf("unknown slash error = %v, submitted=%+v", err, service.submitted)
	}
}

func (s *configSlashTestService) ConfigureControllerOption(_ context.Context, req appserver.SessionControllerModeRequest) (AgentStatusSnapshot, error) {
	s.configured = req
	if s.fail != nil {
		return AgentStatusSnapshot{}, s.fail
	}
	result := s.agentStatus
	result.ControllerConfigOptions = slices.Clone(result.ControllerConfigOptions)
	for i, option := range result.ControllerConfigOptions {
		if option.ID == req.ConfigID {
			result.ControllerConfigOptions[i].CurrentValue = req.Value
		}
	}
	return result, nil
}

func TestConfiguredAndAnnouncedACPSlashCollisions(t *testing.T) {
	service := &configSlashTestService{}
	service.agentStatus = AgentStatusSnapshot{SessionID: "chosen", ControllerEpoch: "epoch", ControllerKind: "acp",
		ControllerCommands: []string{"model", "mode", "status", "compact", "connect", "disconnect", "resume"},
		ControllerConfigOptions: []appserver.PresentationConfigOption{
			{ID: "agent-model", Category: "model", Name: "Model", Type: "select", CurrentValue: "m1", Options: []appserver.PresentationSelectOption{
				{Value: "m1", Name: "First", GroupID: "group", GroupName: "Models"}, {Value: "M 2", Name: "Second", GroupID: "group", GroupName: "Models"},
			}},
			{ID: "approval_mode", Category: "mode", Name: "Remote Mode", Type: "select", CurrentValue: "default", Options: []appserver.PresentationSelectOption{{Value: "default", Name: "Default"}}},
			{ID: "status", Type: "boolean", Name: "Status flag", CurrentValue: false},
			{ID: "fast", Type: "boolean", Name: "Fast", CurrentValue: false},
			{ID: "priority", Type: "select", Name: "Priority", Options: []appserver.PresentationSelectOption{{Value: "elevated", Name: "Elevated"}}},
			{ID: "number", Type: "unsupported"},
		},
		ControllerLegacyMode: &appserver.PresentationModeState{CurrentModeID: "legacy", AvailableModes: []appserver.PresentationMode{{ID: "legacy"}}},
	}
	var private string
	router := New(RouterConfig{Service: service, PrivateSlashHandler: func(_ context.Context, req PrivateSlashRequest) (Result, bool, error) {
		if req.Command == "connect" || req.Command == "disconnect" {
			private = req.Command
			return Result{Handled: true}, true, nil
		}
		return Result{}, false, nil
	}})
	send := func(text string) (Result, error) {
		return router.Route(t.Context(), Request{Submission: Submission{Text: text}})
	}
	names := AppendControllerSlash([]string{"status", "model", "compact"}, service.agentStatus, HostAgentSlashes{})
	for _, name := range []string{"model", "acp-model", "agent:model", "mode", "agent:mode", "agent:status", "config:status", "priority", "fast", "compact"} {
		if !slices.Contains(names, name) {
			t.Fatalf("missing %s from %v", name, names)
		}
	}
	if slices.Contains(names, "number") {
		t.Fatalf("unsupported type exposed in %v", names)
	}
	for _, pair := range [][3]string{{"/acp-model group \"M 2\"", "agent-model", "M 2"}, {"/mode default", "approval_mode", "default"}, {"/config:status true", "status", "true"}, {"/fast true", "fast", "true"}, {"/priority elevated", "priority", "elevated"}} {
		result, err := send(pair[0])
		if err != nil || !result.RefreshCommands || service.configured.ConfigID != pair[1] || service.configured.Value != pair[2] ||
			service.configured.Mode != "" || service.configured.ExpectedControllerEpoch != "epoch" {
			t.Fatalf("%q result=%+v request=%+v err=%v", pair[0], result, service.configured, err)
		}
	}
	if _, err := send("/agent:mode tell  me"); err != nil || service.submitted.Text != "/mode tell  me" || service.submitted.ExpectedSessionID != "chosen" || service.submitted.ExpectedControllerEpoch != "epoch" {
		t.Fatalf("Agent command=%+v err=%v", service.submitted, err)
	}
	if result, err := send("/status"); err != nil || result.SlashResult == nil || result.SlashResult.Kind != SlashCommandResultStatus {
		t.Fatalf("host command=%+v err=%v", result, err)
	}
	service.submitted = Submission{}
	for _, command := range []string{"connect", "disconnect"} {
		if _, err := send("/" + command); err != nil || private != command || service.submitted.Text != "" {
			t.Fatalf("host %s resolved to %q, prompt=%+v err=%v", command, private, service.submitted, err)
		}
	}
	if _, err := send("/resume"); err != nil || service.submitted.Text != "" {
		t.Fatalf("host resume issued prompt=%+v err=%v", service.submitted, err)
	}
	if _, err := send("/model native-profile none"); err != nil || service.usedModel != "native-profile" || service.submitted.Text != "" {
		t.Fatalf("host model=%q prompt=%+v err=%v", service.usedModel, service.submitted, err)
	}
	service.fail = errors.New("remote rejected")
	if result, err := send("/priority elevated"); err == nil || len(result.Events) != 0 {
		t.Fatalf("rejection echoed success: result=%+v err=%v", result, err)
	}
}

func TestACPCompactAnnouncementWithdrawalAndNativeSwitch(t *testing.T) {
	service := &fakeService{agentStatus: AgentStatusSnapshot{
		SessionID: "selected", ControllerKind: "acp", ControllerEpoch: "old", ControllerCommands: []string{"compact"},
	}}
	router := New(RouterConfig{Service: service})
	route := func(text string) (Result, error) {
		return router.Route(t.Context(), Request{Submission: Submission{Text: text}})
	}
	if _, err := route("/compact"); err != nil || service.submitted.Text != "/compact" || service.compacted {
		t.Fatalf("advertised dispatch %+v native=%v err=%v", service.submitted, service.compacted, err)
	}
	service.agentStatus.ControllerCommands = nil
	service.submitted = Submission{}
	for _, line := range []string{"/compact", "/test", "/agent:compact"} {
		service.submitted = Submission{}
		if _, err := route(line); err != nil || service.submitted.Text != line || service.submitted.ExpectedControllerEpoch != "" || service.compacted {
			t.Fatalf("%s ordinary prompt %+v native=%v err=%v", line, service.submitted, service.compacted, err)
		}
	}
	service.submitted = Submission{}
	service.agentStatus.ControllerEpoch = "new"
	service.agentStatus.ControllerKind = "kernel"
	if _, err := route("/compact"); err != nil || !service.compacted || service.submitted.Text != "" {
		t.Fatalf("native dispatch %+v native=%v err=%v", service.submitted, service.compacted, err)
	}
}

func TestACPConfigLegacyModeUsesLegacyRequest(t *testing.T) {
	service := &configSlashTestService{}
	service.agentStatus = AgentStatusSnapshot{SessionID: "chosen", ControllerEpoch: "epoch", ControllerKind: "acp",
		ControllerLegacyMode: &appserver.PresentationModeState{CurrentModeID: "default", AvailableModes: []appserver.PresentationMode{{ID: "default", Name: "Default"}}},
	}
	result, err := New(RouterConfig{Service: service}).Route(t.Context(), Request{Submission: Submission{Text: "/mode default"}})
	if err != nil || !result.RefreshCommands || service.configured.Mode != "default" || service.configured.ConfigID != "" {
		t.Fatalf("legacy result=%+v request=%+v err=%v", result, service.configured, err)
	}
}
