package sessionprofile

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestApplicationProfileJSONRejectsUnknownAndNullNativeAuthority(t *testing.T) {
	for _, raw := range []string{
		`{"native_tools":null}`,
		`{"tool_sets":null}`,
		`{"unexpected":"ignored"}`,
		`{"workspace":{"cwd":"/tmp","unexpected":true}}`,
		`{"permissions":{"mode":"workspace-write","unexpected":true}}`,
	} {
		var profile Profile
		if err := json.Unmarshal([]byte(raw), &profile); err == nil {
			t.Fatalf("accepted unsupported profile fields: %s", raw)
		}
	}
}

func TestApplicationWorkspaceAndPermissionsProfileValidation(t *testing.T) {
	root := t.TempDir()
	profile := Profile{Version: "v1", Model: "configured", ToolsVersion: "v1", Execution: "workspace-write", Workspace: Workspace{CWD: filepath.Join(root, "application-notebook"), Access: []WorkspaceAccess{{Path: filepath.Join(root, "extras"), Mode: "read-only"}, {Path: filepath.Join(root, "output"), Mode: "read-write"}}}, Permissions: Permissions{Mode: "workspace-write", ApprovalMode: "manual"}, NativeTools: []string{"Read", "Write", "RunCommand"}}
	if err := ValidateProfile(profile); err != nil {
		t.Fatalf("explicit native profile rejected: %v", err)
	}
	for _, mutate := range []struct {
		name string
		run  func(*Profile)
	}{
		{"relative cwd", func(p *Profile) { p.Workspace.CWD = "relative" }},
		{"relative access", func(p *Profile) { p.Workspace.Access[0].Path = "relative" }},
		{"unknown access mode", func(p *Profile) { p.Workspace.Access[0].Mode = "all" }},
		{"unknown native tool", func(p *Profile) { p.NativeTools = []string{"CustomExecutor"} }},
		{"duplicate native tool", func(p *Profile) { p.NativeTools = []string{"Write", "Write"} }},
		{"unknown tool set", func(p *Profile) { p.ToolSets = []ToolSet{"future"} }},
		{"duplicate tool set", func(p *Profile) { p.ToolSets = []ToolSet{ToolSetCollaboration, ToolSetCollaboration} }},
		{"fs without workspace", func(p *Profile) { p.Execution, p.NativeTools, p.ToolSets = "tools-only", nil, []ToolSet{ToolSetFS} }},
		{"shell without workspace", func(p *Profile) { p.Execution, p.NativeTools, p.ToolSets = "tools-only", nil, []ToolSet{ToolSetShell} }},
		{"artifacts without workspace", func(p *Profile) {
			p.Execution, p.NativeTools, p.ToolSets = "tools-only", nil, []ToolSet{ToolSetArtifacts}
		}},
		{"obsolete native group", func(p *Profile) { p.ToolSets = []ToolSet{"native"} }},
		{"obsolete resources group", func(p *Profile) { p.ToolSets = []ToolSet{"resources"} }},
		{"implicit minimal group", func(p *Profile) { p.ToolSets = []ToolSet{"minimal"} }},
		{"unsupported read only policy", func(p *Profile) { p.Permissions.Mode = "read-only" }},
		{"native tools without execution", func(p *Profile) { p.Execution = "tools-only" }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			candidate := profile
			candidate.Workspace.Access = append([]WorkspaceAccess(nil), profile.Workspace.Access...)
			mutate.run(&candidate)
			if err := ValidateProfile(candidate); err == nil {
				t.Fatal("unsafe/unsupported profile accepted")
			}
		})
	}
	profile.Permissions.Mode = "danger-full-access"
	if err := ValidateProfile(profile); err != nil {
		t.Fatalf("explicit exceptional mode rejected: %v", err)
	}
}

func TestProfileToolSetPresenceAndDefaults(t *testing.T) {
	sets := []ToolSet{ToolSetFS, ToolSetShell, ToolSetWeb, ToolSetPlanning, ToolSetArtifacts, ToolSetCollaboration, ToolSetComputerUse}
	for _, tc := range []struct {
		mode string
		raw  string
		want [7]bool
	}{
		{"workspace-write", `{}`, [7]bool{true, true, false, false, true, true, true}},
		{"tools-only", `{}`, [7]bool{false, false, false, false, false, true, true}},
		{"workspace-write", `{"tool_sets":[]}`, [7]bool{}},
		{"workspace-write", `{"tool_sets":["fs","web","shell","artifacts"]}`, [7]bool{true, true, true, false, true, false, false}},
		{"tools-only", `{"tool_sets":["web","planning"]}`, [7]bool{false, false, true, true, false, false, false}},
		{"tools-only", `{"tool_sets":["computer_use"]}`, [7]bool{false, false, false, false, false, false, true}},
	} {
		p := Profile{Version: "v1", Model: "configured", ToolsVersion: "v1", Execution: tc.mode}
		var selection Profile
		if err := json.Unmarshal([]byte(tc.raw), &selection); err != nil {
			t.Fatal(err)
		}
		p.ToolSets = selection.ToolSets
		if err := ValidateNewProfile(p); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var roundTrip Profile
		if err := json.Unmarshal(raw, &roundTrip); err != nil || (roundTrip.ToolSets == nil) != (p.ToolSets == nil) {
			t.Fatalf("tool sets changed presence in %s: %+v, %v", raw, roundTrip.ToolSets, err)
		}
		for i, set := range sets {
			if roundTrip.HasToolSet(set) != tc.want[i] {
				t.Errorf("%s %s, set %q, want %t", tc.mode, tc.raw, set, tc.want[i])
			}
		}
	}
	var patch ConfigurationPatch
	if err := json.Unmarshal([]byte(`{"tool_sets":null}`), &patch); err == nil {
		t.Fatal("null patch accepted")
	}
}
