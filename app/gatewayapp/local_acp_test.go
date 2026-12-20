package gatewayapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	taskapi "github.com/caelis-labs/caelis/agent-sdk/task"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/sendmessage"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/spawn"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/task"
	"github.com/caelis-labs/caelis/control/agentbinding"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
	"github.com/caelis-labs/caelis/internal/acpagentenv"
	assembly "github.com/caelis-labs/caelis/internal/controlassembly"
	"github.com/caelis-labs/caelis/internal/kernel"
	"github.com/caelis-labs/caelis/surfaces/headless"
)

func TestLocalStackInjectsOnlySelfUntilProfileIsBound(t *testing.T) {
	ctx := context.Background()
	stack, activeSession := newStackWithAssemblyForToolTest(t, assembly.ResolvedAssembly{
		Agents: []assembly.AgentConfig{{
			Name: "helper", Description: "bounded ACP helper", Command: "go",
			Args: []string{"run", "./internal/acpe2eagent"}, WorkDir: repoRootForGatewayAppTest(t),
		}},
	})
	resolved, err := stack.composition.currentGateway().Resolver().ResolveTurn(ctx, kernel.TurnIntent{SessionRef: activeSession.SessionRef})
	if err != nil {
		t.Fatalf("ResolveTurn() error = %v", err)
	}
	if !toolSetHas(resolved.RunRequest.AgentSpec.Tools, spawn.ToolName) ||
		!toolSetHas(resolved.RunRequest.AgentSpec.Tools, task.ToolName) ||
		!toolSetHas(resolved.RunRequest.AgentSpec.Tools, sendmessage.ToolName) {
		t.Fatalf("tools = %#v, want explicit SPAWN, Task, and SendMessage capabilities", resolved.RunRequest.AgentSpec.Tools)
	}
	if !spawnToolHasAgent(resolved.RunRequest.AgentSpec.Tools, "self") {
		t.Fatal("SPAWN Agent enum missing self")
	}
	for _, hidden := range []string{"breeze", "orbit", "zenith", "helper", string(agentbinding.HandleReviewer), guardianSceneID} {
		if spawnToolHasAgent(resolved.RunRequest.AgentSpec.Tools, hidden) {
			t.Fatalf("SPAWN Agent enum exposes unbound or system Agent %q", hidden)
		}
	}
	if spawnToolRequiresAgent(resolved.RunRequest.AgentSpec.Tools) {
		t.Fatal("SPAWN Agent is required despite self default")
	}

	bindProfileToModelForToolTest(t, stack, agentbinding.HandleOrbit)
	resolved, err = stack.composition.currentGateway().Resolver().ResolveTurn(ctx, kernel.TurnIntent{SessionRef: activeSession.SessionRef})
	if err != nil {
		t.Fatalf("ResolveTurn(bound Orbit) error = %v", err)
	}
	if !spawnToolHasAgent(resolved.RunRequest.AgentSpec.Tools, "orbit") {
		t.Fatal("SPAWN Agent enum missing explicitly bound Orbit")
	}
	for _, hidden := range []string{"breeze", "zenith"} {
		if spawnToolHasAgent(resolved.RunRequest.AgentSpec.Tools, hidden) {
			t.Fatalf("SPAWN Agent enum exposes unbound profile %q", hidden)
		}
	}
}

func TestSpawnedSubagentSessionCannotReceiveNestedSpawn(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	stack := newStackForToolTest(t, assembly.ResolvedAssembly{})
	child, err := stack.composition.sessions.StartSession(ctx, session.StartSessionRequest{
		AppName: stack.composition.authorities.appName,
		UserID:  stack.composition.authorities.userID,
		Workspace: session.WorkspaceRef{
			Key: stack.composition.workspace.Key,
			CWD: stack.composition.workspace.CWD,
		},
		Metadata: map[string]any{
			sessionvisibility.MetadataSystemManagedAgent:  sessionvisibility.SystemManagedAgentSubagent,
			sessionvisibility.MetadataSystemManagedParent: "parent-session",
			sessionvisibility.MetadataSystemManagedTask:   "spawn-task-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := stack.composition.currentGateway().Resolver().ResolveTurn(ctx, kernel.TurnIntent{SessionRef: child.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	if toolSetHas(resolved.RunRequest.AgentSpec.Tools, spawn.ToolName) {
		t.Fatalf("spawned child tools = %#v, must not include nested Spawn", resolved.RunRequest.AgentSpec.Tools)
	}
	if !toolSetHas(resolved.RunRequest.AgentSpec.Tools, sendmessage.ToolName) {
		t.Fatalf("spawned child tools = %#v, want SendMessage", resolved.RunRequest.AgentSpec.Tools)
	}
	childPrompt := stringFromMap(resolved.RunRequest.AgentSpec.Metadata, "system_prompt")
	if strings.Contains(childPrompt, "## Collaboration") {
		t.Fatalf("spawned collaborator prompt retained main-only collaboration guidance:\n%s", childPrompt)
	}
	if strings.Contains(childPrompt, "## Shared Workspace") {
		t.Fatalf("spawned collaborator prompt retained removed shared-workspace guidance:\n%s", childPrompt)
	}
}

func TestReviewCollaborationFollowsTaskTargetBeforeAttach(t *testing.T) {
	for _, selector := range []string{"reviewer", "orbit", "source-only"} {
		t.Run(selector, func(t *testing.T) {
			ctx := t.Context()
			stack, parent := newStackWithAssemblyForToolTest(t, assembly.ResolvedAssembly{})
			entry := &taskapi.Entry{
				TaskID: "review-task", Handle: "lina", Kind: taskapi.KindSubagent,
				Session: parent.SessionRef, State: taskapi.StatePrepared,
				Spec: map[string]any{"target": taskapi.Target{Selector: selector}, "participant_role": string(session.ParticipantRoleSidecar)},
			}
			if selector == "source-only" {
				delete(entry.Spec, "target")
				entry.Metadata = map[string]any{"source": "slash_review"}
			}
			if err := stack.composition.authorities.taskStore.Upsert(ctx, entry); err != nil {
				t.Fatal(err)
			}
			child, err := stack.composition.sessions.StartSession(ctx, session.StartSessionRequest{
				AppName: parent.AppName, UserID: parent.UserID,
				Workspace: session.WorkspaceRef{Key: stack.composition.workspace.Key, CWD: stack.composition.workspace.CWD},
				Metadata: map[string]any{
					sessionvisibility.MetadataSystemManagedAgent:  sessionvisibility.SystemManagedAgentSubagent,
					sessionvisibility.MetadataSystemManagedParent: parent.SessionID,
					sessionvisibility.MetadataSystemManagedTask:   entry.TaskID,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			turn, err := stack.composition.currentGateway().Resolver().ResolveTurn(ctx, kernel.TurnIntent{SessionRef: child.SessionRef})
			if err != nil {
				t.Fatal(err)
			}
			spec := turn.RunRequest.AgentSpec
			for _, name := range []string{"Read", "Grep", "Task"} {
				if !toolSetHas(spec.Tools, name) {
					t.Errorf("missing %s", name)
				}
			}
			for _, name := range []string{"StartThread", "ReadThread", "WaitThread", "ReadMessages", "ListThreads", "SendMessage"} {
				want := selector == "orbit" && (name == "ReadMessages" || name == "ListThreads" || name == "SendMessage")
				if toolSetHas(spec.Tools, name) != want {
					t.Errorf("%s presence, want %t", name, want)
				}
				if spec.DeferredTools != nil && toolSetHas(spec.DeferredTools.Tools(), name) {
					t.Errorf("deferred %s", name)
				}
				if source, ok := spec.DeferredTools.(tool.NamedSource); ok {
					if _, found, err := source.Lookup(ctx, name); found || err != nil {
						t.Errorf("lookup %s = %t, %v", name, found, err)
					}
				}
			}
		})
	}
}

func TestBuiltinChildFirstProviderRequestIncludesAssignedHandle(t *testing.T) {
	provider := newHostedChildInputTestProvider(t, false)
	host := newHostedChildInputTestStack(t, provider)
	ctx := context.Background()
	parent, err := startGatewayAppTestSession(ctx, host, "parent-first-prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err = host.composition.authorities.taskStore.Upsert(ctx, &taskapi.Entry{
		TaskID: "task-first-prompt", Handle: "orbit", Kind: taskapi.KindSubagent,
		Session: parent.SessionRef, State: taskapi.StateRunning,
		Metadata: map[string]any{"participant_role": string(session.ParticipantRoleSidecar)},
	}); err != nil {
		t.Fatal(err)
	}
	child, err := host.composition.sessions.StartSession(ctx, session.StartSessionRequest{
		AppName: host.composition.authorities.appName,
		UserID:  host.composition.authorities.userID,
		Workspace: session.WorkspaceRef{
			Key: host.composition.workspace.Key,
			CWD: host.composition.workspace.CWD,
		},
		Metadata: map[string]any{
			sessionvisibility.MetadataSystemManagedAgent:  sessionvisibility.SystemManagedAgentSubagent,
			sessionvisibility.MetadataSystemManagedParent: parent.SessionID,
			sessionvisibility.MetadataSystemManagedTask:   "task-first-prompt",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runHeadlessOnceForGatewayAppTest(ctx, host, child, child.SessionID, "do the assigned work", headless.Options{}); err != nil {
		t.Fatal(err)
	}
	parentNow, err := host.composition.sessions.Session(ctx, parent.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(parentNow.Participants) != 0 {
		t.Fatalf("parent participants = %#v, first provider request must not require attach", parentNow.Participants)
	}
	messages := string(provider.LastMessages())
	for _, want := range []string{
		"Your assigned handle is orbit.",
		"Address the parent as parent.",
		"Your role is sidecar.",
		"Use SendMessage to report meaningful progress or blockers to parent.",
		"Use ReadMessages for an unread page",
	} {
		if !strings.Contains(messages, want) {
			t.Fatalf("first provider request missing %q:\n%s", want, messages)
		}
	}
	for _, unavailable := range []string{"StartThread", "ReadThread", "WaitThread", "CAELIS_COLLABORATION_TOKEN"} {
		if strings.Contains(messages, unavailable) {
			t.Fatalf("first provider request mentions %q:\n%s", unavailable, messages)
		}
	}
}

func TestPresentationSourceAvailableCommandsExposeOnlyBoundProfilesAndHideRosterAgents(t *testing.T) {
	stack, activeSession := newStackWithAssemblyForToolTest(t, assembly.ResolvedAssembly{
		Agents: []assembly.AgentConfig{{
			Name: "helper", Description: "bounded ACP helper", Command: "go",
			Args: []string{"run", "./internal/acpe2eagent"}, WorkDir: repoRootForGatewayAppTest(t),
		}},
	})
	commands, err := stack.PresentationSource(nil, false, nil).AvailableCommands(context.Background(), activeSession.SessionID)
	if err != nil {
		t.Fatalf("AvailableCommands() error = %v", err)
	}
	for _, profile := range []string{"breeze", "orbit", "zenith"} {
		if acpCommandForToolTest(commands, profile) != nil {
			t.Fatalf("AvailableCommands() = %#v, should hide unbound /%s", commands, profile)
		}
	}
	bindProfileToModelForToolTest(t, stack, agentbinding.HandleOrbit)
	commands, err = stack.PresentationSource(nil, false, nil).AvailableCommands(context.Background(), activeSession.SessionID)
	if err != nil {
		t.Fatalf("AvailableCommands(bound Orbit) error = %v", err)
	}
	if acpCommandForToolTest(commands, "orbit") == nil {
		t.Fatalf("AvailableCommands() = %#v, want bound /orbit", commands)
	}
	for _, profile := range []string{"breeze", "zenith"} {
		if acpCommandForToolTest(commands, profile) != nil {
			t.Fatalf("AvailableCommands() = %#v, should hide unbound /%s", commands, profile)
		}
	}
	for _, hidden := range []string{"helper", "lead", string(agentbinding.HandleReviewer), guardianSceneID, "agent", "subagent"} {
		if acpCommandForToolTest(commands, hidden) != nil {
			t.Fatalf("AvailableCommands() exposes removed or system command %q: %#v", hidden, commands)
		}
	}
	if acpCommandForToolTest(commands, "model") != nil {
		t.Fatalf("AvailableCommands() exposes /model even though ACP has a dedicated model-selection channel: %#v", commands)
	}
	activeSession, err = stack.composition.sessions.BindController(context.Background(), session.BindControllerRequest{
		SessionRef: activeSession.SessionRef,
		Binding: session.ControllerBinding{
			Kind: session.ControllerKindACP, ControllerID: "helper", AgentName: "helper", EpochID: "epoch-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	commands, err = stack.PresentationSource(nil, false, nil).AvailableCommands(context.Background(), activeSession.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if acpCommandForToolTest(commands, "compact") != nil {
		t.Fatalf("AvailableCommands() = %#v, should hide /compact for external ACP controller", commands)
	}
}

func bindProfileToModelForToolTest(t *testing.T, stack *Stack, handle agentbinding.Handle) {
	t.Helper()
	modelProfile, err := stack.connectTestModel(ModelConfig{
		Provider: "ollama",
		API:      model.APIOllama,
		Model:    "bound-" + string(handle),
	})
	if err != nil {
		t.Fatalf("Connect(bound %s model) error = %v", handle, err)
	}
	if _, err = stack.testAgentBindings().BindAgentBinding(context.Background(), agentbinding.Binding{
		Handle: handle, ProfileID: modelProfile.ID, Effort: modelProfile.Effort.DefaultEffort,
	}); err != nil {
		t.Fatalf("BindAgentBinding(%s) error = %v", handle, err)
	}
}

func TestACPProfileCommandDescriptionIncludesBoundModel(t *testing.T) {
	if detail := availableProfileDescription(agentbinding.HandleStatus{}); detail != "Unbound; configure it with /team in the TUI." {
		t.Fatalf("unbound profile description = %q", detail)
	}
	detail := availableProfileDescription(agentbinding.HandleStatus{
		Definition: agentbinding.Definition{Handle: agentbinding.HandleOrbit, Description: "General implementation."},
		Binding: agentbinding.Binding{
			Handle: agentbinding.HandleOrbit, ProfileID: "provider:sol", Effort: "high",
		},
		Profile: modelprofile.ModelProfile{ID: "provider:sol", DisplayName: "openai-codex/gpt-5.6-sol"},
	})
	for _, want := range []string{"General implementation", "openai-codex/gpt-5.6-sol", "[high]"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("availableProfileDescription() = %q, want %q", detail, want)
		}
	}
}

func TestLocalStackFailsOnInvalidSelfAgentEnv(t *testing.T) {
	t.Setenv(acpagentenv.EnvCommand, "/opt/acp-helper")
	t.Setenv(acpagentenv.EnvArgsJSON, `{"bad":true}`)
	workdir := t.TempDir()
	_, err := newTestLocalStack(Config{
		AppName: "caelis", UserID: "invalid-self-agent-env-test", StoreDir: t.TempDir(),
		WorkspaceKey: workdir, WorkspaceCWD: workdir, SkillDirs: []string{t.TempDir()},
		Sandbox: SandboxConfig{RequestedType: "host"},
	})
	if err == nil || !strings.Contains(err.Error(), acpagentenv.EnvArgsJSON) {
		t.Fatalf("NewLocalStack() error = %v, want self-Agent env parse error", err)
	}
}

func acpCommandForToolTest(commands []appserver.PresentationCommand, name string) *appserver.PresentationCommand {
	for i := range commands {
		if strings.EqualFold(strings.TrimSpace(commands[i].Name), strings.TrimSpace(name)) {
			return &commands[i]
		}
	}
	return nil
}

func newStackWithAssemblyForToolTest(t *testing.T, resolved assembly.ResolvedAssembly) (*Stack, session.Session) {
	t.Helper()
	stack := newStackForToolTest(t, resolved)
	activeSession, err := startGatewayAppTestSession(context.Background(), stack, "")
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	return stack, activeSession
}

// Kept as a semantic alias for focused catalog tests that need an initially
// empty ModelProfile set. Guardian and Reviewer are always available scenes.
func newStackForToolTest(t *testing.T, resolved assembly.ResolvedAssembly) *Stack {
	t.Helper()
	workdir := t.TempDir()
	stack, err := newGatewayAppTestStack(t, Config{
		AppName: "caelis", UserID: "tool-test", StoreDir: t.TempDir(),
		WorkspaceKey: workdir, WorkspaceCWD: workdir, ApprovalMode: "auto-review",
		Assembly: resolved, SkillDirs: []string{t.TempDir()},
		Sandbox: SandboxConfig{RequestedType: "host"},
		Model:   ModelConfig{Provider: "ollama", Model: "llama3"},
	})
	if err != nil {
		t.Fatalf("NewLocalStack() error = %v", err)
	}
	return stack
}

func toolSetHas(tools []tool.Tool, name string) bool {
	for _, candidate := range tools {
		if candidate != nil && strings.EqualFold(strings.TrimSpace(candidate.Definition().Name), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

func spawnToolHasAgent(tools []tool.Tool, name string) bool {
	for _, candidate := range tools {
		if candidate == nil || !strings.EqualFold(strings.TrimSpace(candidate.Definition().Name), spawn.ToolName) {
			continue
		}
		properties, _ := candidate.Definition().InputSchema["properties"].(map[string]any)
		agentProperty, _ := properties["agent"].(map[string]any)
		values, _ := agentProperty["enum"].([]string)
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(name)) {
				return true
			}
		}
	}
	return false
}

func spawnToolRequiresAgent(tools []tool.Tool) bool {
	for _, candidate := range tools {
		if candidate == nil || !strings.EqualFold(strings.TrimSpace(candidate.Definition().Name), spawn.ToolName) {
			continue
		}
		required, _ := candidate.Definition().InputSchema["required"].([]string)
		for _, value := range required {
			if strings.EqualFold(strings.TrimSpace(value), "agent") {
				return true
			}
		}
	}
	return false
}

func agentConfigForToolTest(agents []assembly.AgentConfig, name string) (assembly.AgentConfig, bool) {
	for _, candidate := range agents {
		if strings.EqualFold(strings.TrimSpace(candidate.Name), strings.TrimSpace(name)) {
			return candidate, true
		}
	}
	return assembly.AgentConfig{}, false
}

func repoRootForGatewayAppTest(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("repo root not found")
		}
		dir = parent
	}
}
