package gatewayapp

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	policyapi "github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func TestTurnUsesEffectiveSandboxRootsAndNetwork(t *testing.T) {
	workspace, configured := t.TempDir(), t.TempDir()
	stack, err := newGatewayAppTestStack(t, Config{
		StoreDir: t.TempDir(), WorkspaceCWD: workspace,
		Sandbox: SandboxConfig{WritableRoots: []string{configured, workspace, configured}, NetworkEnabled: new(false)},
		Model:   ModelConfig{Provider: "ollama", API: model.APIOllama, Model: "llama3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err := startGatewayAppTestSession(t.Context(), stack, "policy")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := stack.composition.currentGateway().Resolver().ResolveTurn(t.Context(), kernel.TurnIntent{SessionRef: active.SessionRef})
	if err != nil {
		t.Fatal(err)
	}
	metadata := turn.RunRequest.AgentSpec.Metadata
	roots, _ := metadata[policyapi.MetadataWritableRoots].([]string)
	// The Session CWD is canonical even when TMPDIR uses a symlink.
	canonical, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(roots, []string{canonical, configured}) || metadata["policy_network_enabled"] != false {
		t.Fatalf("turn roots = %v, network = %v", roots, metadata["policy_network_enabled"])
	}
}

func TestSandboxConfigToPortAddsSafeWorkspaceWithoutMutatingStoredRoots(t *testing.T) {
	workspace := t.TempDir()
	configured := t.TempDir()
	stored := SandboxConfig{WritableRoots: []string{configured}}

	got := sandboxConfigToPort(stored, workspace, t.TempDir(), "")

	if want := []string{configured}; !slices.Equal(stored.WritableRoots, want) {
		t.Fatalf("stored WritableRoots mutated: %#v", stored.WritableRoots)
	}
	if want := []string{workspace, configured}; !slices.Equal(got.WritableRoots, want) {
		t.Fatalf("port WritableRoots = %#v, want %#v", got.WritableRoots, want)
	}
}

func TestSandboxConfigToPortInjectsProcessHostAuthority(t *testing.T) {
	authority := t.TempDir()
	got := sandboxConfigToPort(SandboxConfig{}, t.TempDir(), t.TempDir(), authority)
	if got.HostAuthorityDir != authority {
		t.Fatalf("HostAuthorityDir = %q, want %q", got.HostAuthorityDir, authority)
	}
}
