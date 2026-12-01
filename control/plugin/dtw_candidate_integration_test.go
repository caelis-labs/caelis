package plugin

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/mcp"
)

// This uses an independently verified platform package. Install and protocol
// checks do not establish Runtime approval or real desktop effects.
func TestDesktopWorldStandardCandidateInstallAndProtocol(t *testing.T) {
	root := os.Getenv("CAELIS_DTW_CANDIDATE_ROOT")
	if root == "" {
		t.Skip("set CAELIS_DTW_CANDIDATE_ROOT to a verified standard Plugin root")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	host := &memoryHost{dir: t.TempDir()}
	installed, err := NewService(host).Install(ctx, root)
	if err != nil || !installed.Enabled || installed.ID != "desktop-world" || installed.Name != "desktop-world" || len(installed.Skills) == 0 {
		t.Fatalf("standard Install = %+v, %v", installed, err)
	}
	contributions, err := ResolveContributions(host.state.Plugins, RuntimePaths{StoreDir: host.dir})
	if err != nil || len(contributions.MCPServerSpecs) != 1 || len(contributions.SkillBundles) != 1 {
		t.Fatalf("standard contributions = %+v, %v", contributions, err)
	}
	connect := func(t *testing.T) *mcp.Manager {
		t.Helper()
		manager, err := mcp.NewManager(ctx, contributions.MCPServerSpecs, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		select {
		case <-manager.Initialized():
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return manager
	}
	manager := connect(t)
	all := dtwCandidateTools(t, manager)
	var schema struct {
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
		AdditionalProperties bool                       `json:"additionalProperties"`
	}
	raw, _ := json.Marshal(all["exec"].Definition().InputSchema)
	if err := json.Unmarshal(raw, &schema); err != nil || !slices.Equal(schema.Required, []string{"app", "source"}) || len(schema.Properties) != 2 || schema.AdditionalProperties {
		t.Fatalf("exec must accept only app and source: %s, %v", raw, err)
	}
	t.Run("inventory formats", func(t *testing.T) {
		if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" {
			t.Skip("the real candidate needs a local test X11 display for app inventory")
		}
		const probe = "caelis-dtw-empty-inventory-probe"
		apps := dtwCandidateCall(t, ctx, all["apps"], map[string]any{"query": probe})
		if _, ok := apps.Structured(); ok || len(apps.Content) != 1 {
			t.Fatalf("default apps should carry only mixed text: %+v", apps)
		}
		if text, ok := apps.Content[0].(tool.Text); !ok || !strings.Contains(string(text), "\n\nApps (app, name, state)\n  (none)") {
			t.Fatalf("default apps did not include an indented inventory: %+v", apps)
		}
		typed := dtwCandidateInvoke(t, mcp.WithJSONOutput(ctx, "dev.caelis.dtw/output"), all["apps"], map[string]any{"query": probe})
		var inventory []struct{ App, Name string }
		if err := json.Unmarshal(typed["apps"], &inventory); err != nil || len(inventory) != 0 {
			t.Fatalf("explicit apps inventory = %s, %v", typed["apps"], err)
		}
	})

	t.Run("app state and independent connection", func(t *testing.T) {
		app := os.Getenv("CAELIS_DTW_TEST_APP")
		if app == "" {
			t.Skip("set CAELIS_DTW_TEST_APP to a running test app for state/ledger checks; no desktop action is performed")
		}
		input := map[string]any{"app": app, "source": "state.n=(state.n||0)+1; return state.n;"}
		first := dtwCandidateInvoke(t, ctx, all["exec"], input)
		dtwCandidateState(t, first, 1)
		dtwCandidateState(t, dtwCandidateInvoke(t, ctx, all["exec"], input), 2)

		independent := dtwCandidateTools(t, connect(t))
		dtwCandidateState(t, dtwCandidateInvoke(t, ctx, independent["exec"], input), 1)
	})
}

func dtwCandidateTools(t *testing.T, manager *mcp.Manager) map[string]tool.Tool {
	t.Helper()
	all := map[string]tool.Tool{}
	for _, candidate := range manager.Tools() {
		remote, _ := candidate.Definition().Metadata[mcp.MetadataTool].(string)
		all[remote] = candidate
	}
	if len(all) != 2 || all["apps"] == nil || all["exec"] == nil {
		t.Fatalf("candidate tools = %v", all)
	}
	return all
}

func dtwCandidateCall(t *testing.T, ctx context.Context, candidate tool.Tool, input map[string]any) tool.Result {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := candidate.Call(ctx, tool.Call{ID: "candidate", Name: candidate.Definition().Name, Input: raw})
	if err != nil {
		detail, _ := json.Marshal(result)
		t.Fatalf("candidate %s = %s, %v", candidate.Definition().Name, detail, err)
	}
	return result
}

func dtwCandidateInvoke(t *testing.T, ctx context.Context, candidate tool.Tool, input map[string]any) map[string]json.RawMessage {
	t.Helper()
	result := dtwCandidateCall(t, ctx, candidate, input)
	value, ok := result.Structured()
	var data map[string]json.RawMessage
	if !ok || json.Unmarshal(value, &data) != nil || data == nil {
		t.Fatalf("candidate returned no structured JSON object: %+v", result)
	}
	return data
}

func dtwCandidateState(t *testing.T, data map[string]json.RawMessage, want int) {
	t.Helper()
	var value int
	if err := json.Unmarshal(data["result"], &value); err != nil || value != want || string(data["status"]) != `"completed"` {
		t.Fatalf("state %d: %+v, %v", want, data, err)
	}
}
