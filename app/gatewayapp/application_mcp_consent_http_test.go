package gatewayapp_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/app/gatewayapp"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Count the real Guardian provider requests, durable approval pairs and actual
// dispatches independently. All tools are inert, including the stop operation.
func TestApplicationMCPSourceConsentGuardianHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	var effects atomic.Int32
	remote := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	for _, name := range []string{"tasks", "models", "delegate", "schedule_update"} {
		remote.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				effects.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fixture result"}}}, nil
			})
	}
	endpoint := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return remote }, nil))
	defer endpoint.Close()
	provider := &reviewerHTTPProvider{toolName: "js_exec", decision: `{"option_id":"allow_once"}`}
	host, client, sid := setupReviewerHTTP(t, ctx, t.TempDir(), provider)
	defer host.close(t)
	info, err := host.host.Initialize(ctx)
	if err != nil || !slices.Contains(info.Capabilities, sessionprofile.CapabilityMCPSourceConsent) {
		t.Fatalf("missing source consent capability: %v, %v", info.Capabilities, err)
	}
	feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Subscription.Close()
	server := sessionprofile.MCPServer{Name: "legacy", Transport: "streamable_http", URL: endpoint.URL}
	revision := uint64(1)
	apply := func() map[string]string {
		t.Helper()
		servers := []sessionprofile.MCPServer{server}
		current, err := configurationResult(client.UpdateSessionConfiguration(ctx, configurationCommand(sid, sessionprofile.UpdateConfigurationRequest{
			OperationID: fmt.Sprintf("configure-%d", revision), ExpectedConfigurationRevision: revision,
			Patch: sessionprofile.ConfigurationPatch{MCPServers: &servers},
		})))
		if err != nil || current.Revision != revision+1 || !reflect.DeepEqual(current.Profile.MCPServers, servers) {
			t.Fatalf("configuration at %d = %+v, %v", revision, current, err)
		}
		revision = current.Revision
		ready := waitAtomicApplicationMCPRunning(t, ctx, client, sid, server.Name)
		pins := make(map[string]string)
		for _, detail := range ready.ToolDetails {
			if len(detail.SourceFingerprint) != 64 {
				t.Fatalf("missing callable fingerprint for %q", detail.Name)
			}
			pins[detail.Name] = detail.SourceFingerprint
		}
		return pins
	}
	var calls, reviews int
	invoke := func(label, remoteName, args string, wantReview bool) {
		t.Helper()
		name := server.Name + "__" + remoteName
		provider.mu.Lock()
		provider.args = gatewayapp.CodeModeFixtureArgs(fmt.Sprintf("await tools.search({name:%q});return await tools.call(%q,%s);", name, name, args))
		provider.mu.Unlock()
		result := promptReviewerHTTP(t, ctx, client, sid, label)
		waitApplicationHTTPIdle(t, ctx, client, sid)
		calls++
		want := 0
		if wantReview {
			want = 1
			reviews++
		}
		var pending, resolved, requests int
		for _, event := range reviewerHTTPFacts(t, ctx, host, sid) {
			a := event.Approval
			if a == nil || a.TurnID != result.Target.TurnID {
				continue
			}
			if a.ToolName != name {
				t.Fatalf("%s: unexpected approval for %s", label, a.ToolName)
			}
			if a.Status == session.ApprovalRecordPending {
				pending++
			} else if a.Status == session.ApprovalRecordResolved && a.Approved {
				resolved++
			}
		}
		for _, request := range provider.snapshot() {
			if request["model"] == "reviewer-model" {
				requests++
			}
		}
		t.Logf("%s: approvals=%d resolved=%d cumulative Guardian=%d MCP=%d", label, pending, resolved, requests, effects.Load())
		if pending != want || resolved != want || requests != reviews || int(effects.Load()) != calls {
			t.Fatalf("%s: want %d approvals this Turn, %d total Guardian requests and %d effects", label, want, reviews, calls)
		}
	}
	const stop = `{request:{type:'stop',id:'owned'}}`
	old := apply()
	server.SourceConsents = []sessionprofile.MCPSourceConsent{{Tool: "tasks", SourceFingerprint: old["tasks"], Scope: "operations", OperationPath: "request.type", Operations: []string{"read", "stop"}}}
	server.Name = "caelis_bot"
	pins := apply()
	invoke("old-name-pin", "tasks", stop, true)
	server.SourceConsents[0].SourceFingerprint = pins["tasks"]
	server.SourceConsents = append(server.SourceConsents, sessionprofile.MCPSourceConsent{Tool: "models", SourceFingerprint: pins["models"], Scope: "tool"})
	apply()
	invoke("read", "tasks", `{request:{type:'read'}}`, false)
	invoke("stop", "tasks", stop, false)
	invoke("models", "models", `{}`, false)
	invoke("unknown", "tasks", `{request:{type:'start'}}`, true)
	invoke("delegate", "delegate", `{}`, true)
	invoke("schedule-write", "schedule_update", `{}`, true)
	server.URL += "/replacement"
	apply()
	invoke("changed-endpoint", "tasks", stop, true)
	server.URL = endpoint.URL
	server.SourceConsents = nil
	apply()
	invoke("legacy-client", "tasks", stop, true)
}
