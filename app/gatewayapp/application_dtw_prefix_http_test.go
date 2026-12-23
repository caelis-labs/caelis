package gatewayapp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestApplicationDesktopWorldPrefixOnColdAndRestoredSessionHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	store, workspace := t.TempDir(), t.TempDir()
	var sessionID string
	// The profile persists the ordinary server URL. Gate it separately for
	// each host so shutdown can finish outstanding MCP requests immediately.
	var ordinary atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ordinary.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer other.Close()
	for _, phase := range []string{"create", "restore", "unavailable"} {
		t.Run(phase, func(t *testing.T) {
			otherEntered, otherRelease := make(chan struct{}), make(chan struct{})
			ordinary.Store(desktopWorldPrefixHandler(otherEntered, otherRelease, false))
			entered, release := make(chan struct{}), make(chan struct{})
			var released sync.Once
			unblock := func() { released.Do(func() { close(release) }) }
			endpoint := httptest.NewServer(desktopWorldPrefixHandler(entered, release, phase == "unavailable"))
			defer endpoint.Close()
			load := func(plugin.RuntimePaths) (plugin.Contributions, error) {
				return plugin.Contributions{
					Sources: []plugin.Source{{ID: "desktop-world", Status: "builtin"}},
					MCPServerSpecs: []mcp.ServerSpec{
						{PluginID: "desktop-world", Name: "dtw", Transport: mcp.TransportStreamableHTTP, URL: endpoint.URL, PrefixTools: []string{"apps", "exec"}},
					},
				}, nil
			}
			reply := make(chan struct{})
			var resumed sync.Once
			resume := func() { resumed.Do(func() { close(reply) }) }
			provider := &atomicCapabilityProvider{
				started: make(chan struct{}), hold: reply,
				calls: map[string]struct{ name, args string }{
					"CALL_APPS": {"dtw__apps", `{"query":"dev.caelis.fixture"}`},
					"CALL_EXEC": {"dtw__exec", `{"app":"dev.caelis.fixture.` + phase + `","source":"return await app.look();"}`},
				},
			}
			host := startApplicationHTTPHostWithPackage(t, store, workspace, provider, "host", load)
			defer host.close(t)
			defer close(otherRelease)
			defer resume()
			defer unblock()
			client := host.host
			if phase == "create" {
				status, err := client.SessionStatus(ctx, appserver.StatusRequest{})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := client.ConnectModel(ctx, appserver.ConnectModelRequest{
					WriteBase: appserver.WriteBase{OperationID: "dtw-model", ExpectedRevision: &status.Configuration.Revision},
					Config:    appserver.ConnectConfig{Provider: "custom-chat", Model: "gpt-4.1", BaseURL: "https://provider.invalid/v1", APIKey: "SYNTHETIC_ONLY"},
				}); err != nil {
					t.Fatal(err)
				}
				profile := applicationHTTPProfile()
				profile.Workspace.CWD = workspace
				profile.Execution = "workspace-write"
				profile.Permissions.Mode = "danger-full-access"
				profile.ToolSets = []sessionprofile.ToolSet{sessionprofile.ToolSetFS, sessionprofile.ToolSetWeb, sessionprofile.ToolSetShell, sessionprofile.ToolSetComputerUse}
				profile.MCPServers = []sessionprofile.MCPServer{{Name: "other", Transport: mcp.TransportStreamableHTTP, URL: other.URL}}
				result, err := client.CreateSession(ctx, appserver.CreateSessionRequest{
					WriteBase: appserver.WriteBase{OperationID: "dtw-create"}, Profile: &profile,
				})
				if err != nil || result.Outcome != appserver.OutcomeCommitted {
					t.Fatalf("create = %+v, %v", result, err)
				}
				sessionID = result.SessionID
			}
			feed, err := client.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sessionID})
			if err != nil {
				t.Fatal(err)
			}
			defer feed.Subscription.Close()
			input := "CALL_APPS"
			if phase == "unavailable" {
				input = "BASIC"
			}
			admitted := make(chan error, 1)
			go func() {
				result, err := client.Prompt(ctx, appserver.PromptRequest{
					WriteBase: appserver.WriteBase{SessionID: sessionID, OperationID: "dtw-apps-" + phase}, Input: input, SourceKind: "user",
				})
				if err == nil && result.Outcome != appserver.OutcomeAccepted && result.Outcome != appserver.OutcomeCommitted {
					err = fmt.Errorf("admit first prompt: outcome %s", result.Outcome)
				}
				admitted <- err
			}()
			select {
			case <-entered:
			case err := <-admitted:
				t.Fatalf("activation returned before DTW started: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case err := <-admitted:
				t.Fatalf("activation returned before DTW initialization settled: %v", err)
			case <-time.After(150 * time.Millisecond):
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if phase == "create" {
				select {
				case <-otherEntered:
				case <-ctx.Done():
					t.Fatal("ordinary MCP service did not begin independent initialization")
				}
			}
			unblock()
			select {
			case err := <-admitted:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("activation waited on the deferred MCP source")
			}
			status, err := client.SessionMCPStatus(ctx, sessionID)
			if err != nil || len(status.Plugins) != 1 || status.Plugins[0].ID != "desktop-world" || status.Plugins[0].Status != "assembled" {
				t.Fatalf("package assembly is distinct from MCP readiness: %+v, %v", status.Plugins, err)
			}
			dtw := slices.IndexFunc(status.Servers, func(server sessionprofile.MCPServerStatus) bool { return server.PluginID == "desktop-world" })
			if dtw < 0 || status.Servers[dtw].Ready != (phase != "unavailable") ||
				(phase == "unavailable" && status.Servers[dtw].Status != "failed") {
				t.Fatalf("unexpected DTW service status: %+v", status.Servers)
			}
			otherIndex := slices.IndexFunc(status.Servers, func(server sessionprofile.MCPServerStatus) bool { return server.Name == "other" })
			if otherIndex < 0 || status.Servers[otherIndex].Ready {
				t.Fatalf("deferred source should still be initializing: %+v", status.Servers)
			}
			// No model response was needed for activation or for status to
			// report readiness. The first request must leave even though the
			// unrelated deferred directory is still blocked.
			select {
			case <-provider.started:
			case <-ctx.Done():
				t.Fatal("first model request did not leave after activation")
			}
			resume()
			waitApplicationHTTPIdle(t, ctx, client, sessionID)
			provider.mu.Lock()
			var first []byte
			if len(provider.requests) != 0 {
				first = provider.requests[0]
			}
			provider.mu.Unlock()
			var request struct {
				Tools []struct {
					Function struct {
						Name       string
						Parameters struct {
							Properties map[string]json.RawMessage
							Required   []string
						}
					}
				}
			}
			if err := json.Unmarshal(first, &request); err != nil {
				t.Fatalf("first model request: %v", err)
			}
			names := make(map[string]bool)
			for _, entry := range request.Tools {
				def := entry.Function
				names[def.Name] = true
				switch def.Name {
				case "dtw__apps":
					if _, ok := def.Parameters.Properties["query"]; !ok {
						t.Fatal("apps request lost query schema")
					}
				case "dtw__exec":
					if !slices.Contains(def.Parameters.Required, "app") || !slices.Contains(def.Parameters.Required, "source") {
						t.Fatal("exec request lost its required app and source schema")
					}
				}
			}
			available := phase != "unavailable"
			if names["dtw__apps"] != available || names["dtw__exec"] != available ||
				names["other__apps"] || names["other__exec"] || names["StartThread"] || names["Plan"] ||
				!names["RunCommand"] || !names["Read"] || !names["WebFetch"] || names["PublishArtifact"] || names["ReadResource"] {
				t.Fatalf("initial tools for %s = %v", phase, names)
			}
			if available {
				if !strings.Contains(provider.snapshot(), "DTW_FIXTURE_APP_FOUND") {
					t.Fatal("direct apps call did not return the remote result")
				}
				request, err := client.Prompt(ctx, appserver.PromptRequest{
					WriteBase: appserver.WriteBase{SessionID: sessionID, OperationID: "dtw-exec-" + phase}, Input: "CALL_EXEC", SourceKind: "user",
				})
				if err != nil || (request.Outcome != appserver.OutcomeAccepted && request.Outcome != appserver.OutcomeCommitted) {
					t.Fatalf("admit exec = %+v, %v", request, err)
				}
				ticker := time.NewTicker(15 * time.Millisecond)
				defer ticker.Stop()
				for {
					state, err := client.InspectSession(ctx, appserver.StateRequest{SessionID: sessionID})
					if err != nil {
						t.Fatal(err)
					}
					if active := state.Approval.Active; active != nil {
						if active.Permission == nil || active.Permission.ToolCall.Name != "dtw__exec" ||
							len(active.Permission.Options) != 2 || active.Permission.Options[0].ID != "allow_session" {
							t.Fatalf("direct exec lost native app approval: %+v", active)
						}
						_, err = client.ResolveApproval(ctx, appserver.ResolveApprovalRequest{
							WriteBase: appserver.WriteBase{OperationID: "dtw-approve-" + phase, SessionID: sessionID},
							Target:    active.Target, ApprovalRequestID: string(active.RequestID), Outcome: "selected", OptionID: "allow_session", Approved: true,
						})
						if err != nil {
							t.Fatal(err)
						}
						break
					}
					if !state.Run.Active {
						t.Fatal("direct exec completed without native app approval")
					}
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-ticker.C:
					}
				}
				waitApplicationHTTPIdle(t, ctx, client, sessionID)
				if !strings.Contains(provider.snapshot(), "DTW_FIXTURE_LOOK_OK") {
					t.Fatal("direct exec did not return the remote observation")
				}
			}
		})
	}
}

func desktopWorldPrefixHandler(entered chan<- struct{}, release <-chan struct{}, fail bool) http.Handler {
	var started sync.Once
	type appsQuery struct {
		Query string `json:"query,omitempty"`
	}
	type execRequest struct {
		App    string `json:"app"`
		Source string `json:"source"`
	}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "dtw", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "apps", Description: "Discover applications"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, args appsQuery) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "DTW_FIXTURE_APP_FOUND " + args.Query}}}, nil, nil
		})
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "exec", Description: "Observe an application"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, args execRequest) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "DTW_FIXTURE_LOOK_OK " + args.App + " " + args.Source}}}, nil, nil
		})
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		started.Do(func() { close(entered) })
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
		if fail {
			http.NotFound(w, req)
			return
		}
		handler.ServeHTTP(w, req)
	})
}
