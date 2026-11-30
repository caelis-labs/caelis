package gatewayapp_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/plugin"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/caelis-labs/caelis/internal/testenv/plugintest"
)

func TestApplicationComputerUseSelectionAndSharedConnectionHTTP(t *testing.T) {
	if !builtinComputerUseSupported() {
		t.Skip("this build has no embedded DTW capability")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	audit := filepath.Join(root, "dtw-lifecycle")
	loadFixture, packageRoot := plugintest.DesktopWorld(t)
	var loads atomic.Int32
	load := func(paths plugin.RuntimePaths) (plugin.Contributions, error) {
		loads.Add(1)
		out, err := loadFixture(paths)
		if err == nil {
			spec := &out.MCPServerSpecs[0]
			spec.Transport, spec.Command, spec.URL = mcp.TransportStdio, os.Args[0], ""
			spec.WorkDir, spec.CleanEnvironment = packageRoot, true
			spec.Args = []string{"-test.run=^TestDTWPrefixMCPHelper$", "--", "dtw-prefix-fixture", "dtw", filepath.Join(root, "exec")}
			spec.Env = map[string]string{"CAELIS_ATOMIC_MCP_AUDIT": audit}
		}
		return out, err
	}
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	provider := &atomicCapabilityProvider{
		started: make(chan struct{}), hold: release,
		scripts: map[string]string{
			"SEARCH_COMPUTER": `return await tools.search({names:["dtw__apps","dtw__exec"]});`,
		},
		calls: map[string]struct{ name, args string }{
			"LOAD_DESKTOP": {"Skill", `{"name":"desktop-world:dtw"}`},
		},
	}
	host := startApplicationHTTPHostWithPackage(t, filepath.Join(root, "store"), root, provider, "host", load)
	defer host.close(t)
	defer unblock()
	connectApplicationChildModel(t, ctx, host, "gpt-4.1")
	client := host.host
	info, err := client.Initialize(ctx)
	if err != nil || !slices.Contains(info.Capabilities, sessionprofile.CapabilityComputerUseToolSet) {
		t.Fatalf("computer_use capability not advertised: %+v, %v", info, err)
	}

	create := func(name string, sets []sessionprofile.ToolSet) string {
		t.Helper()
		profile := applicationHTTPProfile()
		profile.ToolSets = sets
		result, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
			WriteBase: appserver.WriteBase{OperationID: "create-" + name}, Profile: &profile,
		})
		if err != nil || result.Outcome != appserver.OutcomeCommitted {
			t.Fatalf("create %s = %+v, %v", name, result, err)
		}
		feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: result.SessionID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = feed.Subscription.Close() })
		return result.SessionID
	}
	prompt := func(sessionID, op, text string) {
		t.Helper()
		result, err := client.Prompt(ctx, appserver.PromptRequest{
			WriteBase: appserver.WriteBase{SessionID: sessionID, OperationID: op}, Input: text, SourceKind: "user",
		})
		if err != nil || (result.Outcome != appserver.OutcomeAccepted && result.Outcome != appserver.OutcomeCommitted) {
			t.Fatalf("prompt %s = %+v, %v", op, result, err)
		}
	}
	check := func(id string, want bool) {
		t.Helper()
		status, err := client.SessionMCPStatus(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		present := slices.ContainsFunc(status.Plugins, func(p sessionprofile.PluginStatus) bool { return p.ID == "desktop-world" })
		server := slices.IndexFunc(status.Servers, func(s sessionprofile.MCPServerStatus) bool { return s.PluginID == "desktop-world" })
		skill := slices.ContainsFunc(status.Skills, func(s sessionprofile.SkillStatus) bool { return s.Name == "desktop-world:dtw" })
		if present != want || (server >= 0) != want || skill != want {
			t.Fatalf("computer_use=%t plugin=%t server index=%d Skill=%t", want, present, server, skill)
		}
		if want && !status.Servers[server].Ready {
			t.Fatalf("DTW MCP not ready: %+v", status.Servers[server])
		}
	}
	patch := func(id, operation string, sets []sessionprofile.ToolSet) {
		t.Helper()
		current, err := client.SessionConfiguration(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.UpdateSessionConfiguration(ctx, configurationCommand(id, sessionprofile.UpdateConfigurationRequest{
			OperationID: operation, ExpectedConfigurationRevision: current.Revision, Patch: sessionprofile.ConfigurationPatch{ToolSets: &sets},
		}))
		if err != nil || result.Outcome != appserver.OutcomeCommitted {
			t.Fatalf("patch %s = %+v, %v", operation, result, err)
		}
	}

	// Keep one excluded run active while an opted-in Session starts in the
	// same Host, and check the two selections before letting either model reply.
	before := loads.Load()
	excluded := create("excluded", []sessionprofile.ToolSet{sessionprofile.ToolSetWeb})
	prompt(excluded, "search-excluded", "SEARCH_COMPUTER")
	select {
	case <-provider.started:
	case <-ctx.Done():
		t.Fatal("excluded Session did not start a model request")
	}
	check(excluded, false)
	if got := loads.Load(); got != before {
		t.Fatalf("excluded Session loaded built-in DTW: %d selections before, %d after", before, got)
	}
	selectComputer := []sessionprofile.ToolSet{sessionprofile.ToolSetComputerUse}
	enabled := create("enabled", selectComputer)
	prompt(enabled, "first-enabled", "LOAD_DESKTOP")
	check(enabled, true)
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for provider.requestAt(1) == "" {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("both Sessions did not reach the provider concurrently")
		}
	}
	if first := provider.requestAt(1); !strings.Contains(first, `"name":"dtw__apps"`) ||
		!strings.Contains(first, `"name":"dtw__exec"`) ||
		!strings.Contains(first, "Desktop World fixture.") {
		t.Fatalf("enabled first request marker=%t apps=%t exec=%t Skill metadata=%t",
			strings.Contains(first, "LOAD_DESKTOP"), strings.Contains(first, "dtw__apps"),
			strings.Contains(first, "dtw__exec"), strings.Contains(first, "Desktop World fixture."))
	}
	check(excluded, false)
	unblock()
	waitApplicationHTTPIdle(t, ctx, client, excluded)
	waitApplicationHTTPIdle(t, ctx, client, enabled)
	if first := provider.requestAt(0); strings.Contains(first, `"name":"dtw__`) || strings.Contains(first, "Desktop World fixture.") {
		t.Fatal("excluded Session sent DTW declarations or Skill metadata")
	}
	if requests := provider.snapshot(); !strings.Contains(requests, "not_found") || !strings.Contains(requests, "Fixture instructions.") {
		t.Fatal("excluded search or enabled Skill load failed")
	}
	patch(excluded, "enable-on-excluded", selectComputer)
	promptAtomicCapabilityClient(t, ctx, client, excluded, "search-now-enabled", "SEARCH_COMPUTER")
	check(excluded, true)
	if tools := provider.lastTools(); !strings.Contains(tools, `"name":"dtw__apps"`) || !strings.Contains(tools, `"name":"dtw__exec"`) {
		t.Fatalf("next model request after enabling is missing DTW: %s", tools)
	}
	waitAtomicAudit(t, audit, "dtw:start:")
	atomicAssertLiveService(t, audit, "dtw", 1)

	patch(enabled, "clear-enabled", []sessionprofile.ToolSet{})
	promptAtomicCapabilityClient(t, ctx, client, enabled, "load-after-clear", "LOAD_DESKTOP")
	check(enabled, false)
	check(excluded, true)
	if last := provider.lastRequest(); !strings.Contains(last, "skill not found") || strings.Contains(provider.lastTools(), `"name":"dtw__`) {
		t.Fatal("revoked package is still callable")
	}
	atomicAssertLiveService(t, audit, "dtw", 1)
	patch(excluded, "clear-last-lease", []sessionprofile.ToolSet{})
	waitAtomicAudit(t, audit, "dtw:stop:")
	atomicAssertLiveService(t, audit, "dtw", 0)

	patch(enabled, "reenable-after-retirement", selectComputer)
	waitAtomicAuditCount(t, audit, "dtw:start:", 2)
	promptAtomicCapabilityClient(t, ctx, client, enabled, "cold-enabled-search", "SEARCH_COMPUTER")
	check(enabled, true)
	check(excluded, false)

	legacy := create("legacy", nil)
	promptAtomicCapabilityClient(t, ctx, client, legacy, "legacy-default", "BASIC")
	check(legacy, true)
}
