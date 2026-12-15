package sessionprofile

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMCPSourceConsentAdmission(t *testing.T) {
	root := t.TempDir()
	server := MCPServer{Name: "owned", Transport: "stdio", Command: filepath.Join(root, "service"), WorkDir: root}
	profile := Profile{Version: "1", ToolsVersion: "1", Model: "model", Execution: "tools-only", MCPServers: []MCPServer{server}}
	rule := MCPSourceConsent{Tool: "tasks", SourceFingerprint: strings.Repeat("c", 64), Scope: "operations", OperationPath: "request.type", Operations: []string{"read", "stop"}}
	profile.MCPServers[0].SourceConsents = []MCPSourceConsent{rule}
	if err := ValidateNewProfile(profile); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*MCPSourceConsent){
		"missing pin":       func(r *MCPSourceConsent) { r.SourceFingerprint = "" },
		"bad pin":           func(r *MCPSourceConsent) { r.SourceFingerprint = strings.Repeat("x", 64) },
		"wildcard":          func(r *MCPSourceConsent) { r.Tool = "*" },
		"implicit scope":    func(r *MCPSourceConsent) { r.Scope = "" },
		"conflicting scope": func(r *MCPSourceConsent) { r.Scope = "tool" },
		"empty path":        func(r *MCPSourceConsent) { r.OperationPath = "" },
		"invalid path":      func(r *MCPSourceConsent) { r.OperationPath = "request..type" },
		"array path":        func(r *MCPSourceConsent) { r.OperationPath = "request[0].type" },
		"no operations":     func(r *MCPSourceConsent) { r.Operations = nil },
		"ambiguous":         func(r *MCPSourceConsent) { r.Operations = []string{"read", "read"} },
		"unbounded":         func(r *MCPSourceConsent) { r.Operations = []string{"*"} },
		"whitespace":        func(r *MCPSourceConsent) { r.Operations = []string{" stop"} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := rule
			mutate(&bad)
			profile.MCPServers[0].SourceConsents = []MCPSourceConsent{bad}
			if err := ValidateNewProfile(profile); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid consent accepted: %v", err)
			}
		})
	}
	profile.MCPServers[0].SourceConsents = []MCPSourceConsent{rule, rule}
	if err := ValidateProfile(profile); !errors.Is(err, ErrInvalid) {
		t.Fatal("duplicate tool admitted")
	}
	server.SourceConsents = []MCPSourceConsent{rule}
	if err := validatePlugins([]Plugin{{Root: root, MCPServers: []MCPServer{server}}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("plugin proxy supplied consent")
	}
	server.Command = "from-path"
	profile.MCPServers[0] = server
	if err := ValidateProfile(profile); !errors.Is(err, ErrInvalid) {
		t.Fatal("PATH-selected service supplied consent")
	}
}

func TestMCPSourceConsentConfigurationUpgrade(t *testing.T) {
	store, path := testStore(t)
	owner := testOwner(t, store, 1)
	binding := testBinding(t, store, owner, "consent")
	old := MCPServer{Name: "jobs", Transport: "streamable_http", URL: "https://service.invalid/mcp"}
	raw, err := json.Marshal(old)
	if err != nil || string(raw) != `{"name":"jobs","transport":"streamable_http","url":"https://service.invalid/mcp"}` {
		t.Fatalf("legacy declaration changed: %s, %v", raw, err)
	}
	update := func(id string, rev uint64, server MCPServer) Configuration {
		t.Helper()
		servers := []MCPServer{server}
		got, err := store.UpdateConfiguration(mutationContext(t.Context()), owner.Scope, binding.SessionID, UpdateConfigurationRequest{
			OperationID: id, ExpectedConfigurationRevision: rev, Patch: ConfigurationPatch{MCPServers: &servers},
		}, nil)
		if err != nil || got.Revision != rev+1 || !reflect.DeepEqual(got.Profile.MCPServers, servers) {
			t.Fatalf("%s: %+v, %v", id, got, err)
		}
		return got
	}
	update("legacy", 1, old)
	pinned := old
	pinned.SourceConsents = []MCPSourceConsent{{Tool: "tasks", SourceFingerprint: strings.Repeat("a", 64), Scope: "operations", OperationPath: "request.type", Operations: []string{"read", "stop"}}}
	want := update("pin", 2, pinned)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.Configuration(t.Context(), owner.Scope, binding.SessionID)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted rules = %+v, %v", got, err)
	}
	if _, err := store.Configuration(t.Context(), PrincipalScope("stranger"), binding.SessionID); err == nil {
		t.Fatal("another owner read the profile")
	}
	untrusted := []MCPServer{old}
	if _, err := store.UpdateConfiguration(mutationContext(t.Context()), PrincipalScope("stranger"), binding.SessionID, UpdateConfigurationRequest{
		OperationID: "replace", ExpectedConfigurationRevision: 3, Patch: ConfigurationPatch{MCPServers: &untrusted},
	}, nil); err == nil {
		t.Fatal("another owner changed the profile")
	}
	update("remove", 3, old)
	history, err := store.ConfigurationRevision(t.Context(), owner.Scope, binding.SessionID, 3)
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("historical consent changed: %+v, %v", history, err)
	}
}
