package controladapter

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	controlstatus "github.com/caelis-labs/caelis/control/status"
	"github.com/caelis-labs/caelis/control/workspacetrust"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/controller"
)

func TestStatusProjectsCanonicalConfigurationRevision(t *testing.T) {
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{Status: StatusRuntimeDeps{
		ConfigurationRevisionFn: func(context.Context) (uint64, error) { return 42, nil },
	}}, "test", "")
	status, err := driver.LightweightStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Configuration.Revision != 42 {
		t.Fatalf("configuration revision = %d, want 42", status.Configuration.Revision)
	}
}

func TestStatusProjectsWorkspaceTrustForAddressedWorkspace(t *testing.T) {
	var gotWorkspace string
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{
		Session: SessionRuntimeDeps{Workspace: session.WorkspaceRef{Key: "project", CWD: "/tmp/project"}},
		Status: StatusRuntimeDeps{
			WorkspaceTrustFn: func(_ context.Context, workspace string) (workspacetrust.Level, error) {
				gotWorkspace = workspace
				return workspacetrust.Untrusted, nil
			},
		},
	}, "test", "")
	status, err := driver.LightweightStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotWorkspace != "/tmp/project" || status.Configuration.WorkspaceTrust != workspacetrust.Untrusted {
		t.Fatalf("workspace/trust = %q/%q", gotWorkspace, status.Configuration.WorkspaceTrust)
	}
}

func TestStatusRequiresWorkspaceTrustOnlyForProjectMCP(t *testing.T) {
	var gotWorkspace string
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{
		Session: SessionRuntimeDeps{Workspace: session.WorkspaceRef{Key: "project", CWD: "/tmp/project"}},
		Status: StatusRuntimeDeps{
			WorkspaceTrustFn: func(context.Context, string) (workspacetrust.Level, error) {
				return workspacetrust.Unknown, nil
			},
			ProjectMCPConfigurationPresentFn: func(_ context.Context, workspace string) (bool, error) {
				gotWorkspace = workspace
				return true, nil
			},
		},
	}, "test", "")
	status, err := driver.LightweightStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotWorkspace != "/tmp/project" || !status.Configuration.WorkspaceTrustRequired {
		t.Fatalf("workspace/required = %q/%v", gotWorkspace, status.Configuration.WorkspaceTrustRequired)
	}
}

func TestStatusSkipsProjectMCPProbeAfterWorkspaceDecision(t *testing.T) {
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{
		Session: SessionRuntimeDeps{Workspace: session.WorkspaceRef{Key: "project", CWD: "/tmp/project"}},
		Status: StatusRuntimeDeps{
			WorkspaceTrustFn: func(context.Context, string) (workspacetrust.Level, error) {
				return workspacetrust.Trusted, nil
			},
			ProjectMCPConfigurationPresentFn: func(context.Context, string) (bool, error) {
				t.Fatal("project MCP presence was probed after trust was decided")
				return false, nil
			},
		},
	}, "test", "")
	status, err := driver.LightweightStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Configuration.WorkspaceTrustRequired {
		t.Fatal("workspace trust required after decision")
	}
}

func TestStatusPropagatesConfigurationRevisionReadFailure(t *testing.T) {
	fault := errors.New("config read failed")
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{Status: StatusRuntimeDeps{
		ConfigurationRevisionFn: func(context.Context) (uint64, error) { return 0, fault },
	}}, "test", "")
	if _, err := driver.LightweightStatus(context.Background()); !errors.Is(err, fault) {
		t.Fatalf("LightweightStatus() error = %v, want %v", err, fault)
	}
}

func TestStatusProjectsEffectiveProcessModelWithoutSession(t *testing.T) {
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{Model: ModelRuntimeDeps{
		EffectiveAliasFn:    func() string { return "chatgpt/gpt-5.6-sol" },
		EffectiveEffortFn:   func() string { return "xhigh" },
		EffectiveFastModeFn: func() bool { return true },
	}}, "test", "")
	status, err := driver.LightweightStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Session.ID != "" || status.ModelStatus.Display != "chatgpt/gpt-5.6-sol [xhigh]" ||
		status.ModelStatus.ReasoningEffort != "xhigh" || !status.ModelStatus.FastMode {
		t.Fatalf("Host effective model status = %#v", status)
	}
}

func TestStatusProjectsACPServiceTier(t *testing.T) {
	for _, value := range []string{"priority", "fast", "default", ""} {
		t.Run(value, func(t *testing.T) {
			active := session.Session{SessionRef: session.SessionRef{SessionID: "work"}, Controller: session.ControllerBinding{Kind: session.ControllerKindACP, AgentName: "codex", EpochID: "epoch"}}
			driver, err := NewStatusAssemblerForSession(t.Context(), StatusAssemblyDeps{Agent: AgentRuntimeDeps{
				ControllerStatusFn: func(context.Context, session.SessionRef) (controller.ControllerStatus, bool, error) {
					return controller.ControllerStatus{Agent: "codex", Model: "model", ConfigOptions: []controller.ControllerConfigOption{{ID: "service_tier", CurrentValue: value}}}, true, nil
				},
			}}, active, "test", "")
			if err != nil {
				t.Fatal(err)
			}
			status, err := driver.LightweightStatus(t.Context())
			if err != nil || status.ModelStatus.FastMode != (value == "fast" || value == "priority") {
				t.Fatalf("ACP speed status = %#v, %v", status.ModelStatus, err)
			}
		})
	}
}

func TestAgentStatusAcceptsOnlyMatchingNonemptyControllerEpoch(t *testing.T) {
	for _, tc := range []struct {
		name, bindingEpoch, liveEpoch string
		want                          bool
	}{
		{name: "matching", bindingEpoch: "current", liveEpoch: "current", want: true},
		{name: "stale", bindingEpoch: "current", liveEpoch: "previous"},
		{name: "no live epoch", bindingEpoch: "current"},
		{name: "no binding epoch", liveEpoch: "current"},
		{name: "both absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := session.ControllerBinding{Kind: session.ControllerKindACP, AgentName: "helper", EpochID: tc.bindingEpoch}
			active := session.Session{SessionRef: session.SessionRef{SessionID: "work"}, Controller: binding}
			driver, err := NewAgentAssemblerForSession(t.Context(), AgentAssemblyDeps{Agent: AgentRuntimeDeps{
				SessionStateFn: func(context.Context, session.SessionRef) (appserver.SessionState, error) {
					return appserver.SessionState{Controller: binding}, nil
				},
				ControllerStatusFn: func(context.Context, session.SessionRef) (controller.ControllerStatus, bool, error) {
					return controller.ControllerStatus{
						EpochID: tc.liveEpoch, Commands: []controller.ControllerCommand{{Name: "compact"}},
						ConfigOptions: []controller.ControllerConfigOption{{ID: "fast", Type: "boolean", CurrentValue: "true"}},
					}, true, nil
				},
			}}, active, "test", "")
			if err != nil {
				t.Fatal(err)
			}
			status, err := driver.AgentStatus(t.Context())
			if err != nil || status.ControllerEpoch != tc.bindingEpoch ||
				slices.Contains(status.ControllerCommands, "compact") != tc.want ||
				(len(status.ControllerConfigOptions) != 0) != tc.want {
				t.Fatalf("AgentStatus() = %#v, %v", status, err)
			}
		})
	}
}

func TestDoctorUnprobedWorkspaceDoesNotInheritStartupSandbox(t *testing.T) {
	status := controlstatus.StatusSnapshot{SandboxStatus: controlstatus.StatusSandbox{
		ResolvedBackend: "windows", FallbackReason: "startup probe", InstallHint: "startup hint",
		Setup: controlstatus.SandboxSetupStatus{Required: true},
	}}
	applyDoctorStatus(&status, DoctorStatusProjection{SandboxRequestedBackend: "auto", SandboxRoute: "sandbox"})
	got := status.SandboxStatus
	if got.ResolvedBackend != "" || got.FallbackReason != "" || got.Setup.Required || got.InstallHint != "" || got.IsolationIntact() {
		t.Fatalf("unprobed workspace inherited startup status: %+v", got)
	}
}

func TestChatGPTStatusUsesConfiguredVendorLabel(t *testing.T) {
	driver := NewStatusAssemblerForHost(StatusAssemblyDeps{Model: ModelRuntimeDeps{
		EffectiveAliasFn:  func() string { return "chatgpt/gpt-6.3-astra" },
		EffectiveEffortFn: func() string { return "medium" },
		ConfigFn: func(alias string) (ModelConfig, bool) {
			return ModelConfig{Provider: "chatgpt", Model: "gpt-6.3-astra", Alias: alias}, alias == "chatgpt/gpt-6.3-astra"
		},
	}}, "test", "")
	status, err := driver.LightweightStatus(t.Context())
	if err != nil || status.ModelStatus.Display != "openai/gpt-6.3-astra [medium]" {
		t.Fatalf("display = %q, err = %v", status.ModelStatus.Display, err)
	}
}
