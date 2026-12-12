package gatewayapp

import (
	"slices"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/shell"
	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func TestApplicationNativeToolSelectionPreservesSDKOrder(t *testing.T) {
	for _, test := range []struct {
		name      string
		selection []string
		want      []string
	}{
		{"default", nil, []string{"Read", "ViewImage", "Write", "Patch", "Glob", "Grep", "RunCommand", "Task", "js_exec", "Listen"}},
		{"empty", []string{}, nil},
		{"subset", []string{"js_exec", "Task", "RunCommand", "Read"}, []string{"Read", "RunCommand", "Task", "js_exec"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tools, err := newApplicationNativeTools(&applicationExecutionRuntime{}, test.selection)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, candidate := range tools {
				name := candidate.Definition().Name
				names = append(names, name)
				if name == "RunCommand" {
					if _, ok := candidate.(*shell.RunCommandTool); !ok {
						t.Fatalf("RunCommand lost its SDK lifecycle owner: %T", candidate)
					}
				}
			}
			if !slices.Equal(names, test.want) {
				t.Fatalf("assembled tools = %v, want %v", names, test.want)
			}
		})
	}
}

func TestApplicationWorkspaceToolSetsAssembleIndependently(t *testing.T) {
	resolver := applicationTurnResolver{
		composition: &runtimeComposition{},
		execution:   &applicationExecutionRuntime{},
	}
	for _, tc := range []struct {
		name       string
		sets       []sessionprofile.ToolSet
		native     []string
		want       []string
		fileSource bool
	}{
		{"empty", []sessionprofile.ToolSet{}, nil, []string{"js_exec", "Task", "Skill"}, false},
		{"fs", []sessionprofile.ToolSet{sessionprofile.ToolSetFS}, []string{"RunCommand", "js_exec", "Read"}, []string{"Read", "js_exec", "Task", "Skill"}, true},
		{"fs without file source", []sessionprofile.ToolSet{sessionprofile.ToolSetFS}, []string{"Read"}, []string{"Read", "js_exec", "Task", "Skill"}, false},
		{"shell", []sessionprofile.ToolSet{sessionprofile.ToolSetShell}, []string{"RunCommand", "js_exec", "Read"}, []string{"RunCommand", "js_exec", "Task", "Skill"}, false},
		{"artifacts", []sessionprofile.ToolSet{sessionprofile.ToolSetArtifacts}, []string{"RunCommand", "js_exec"}, []string{"ReadResource", "PublishArtifact", "js_exec", "Task", "Skill"}, false},
		{"web and planning with legacy filter", []sessionprofile.ToolSet{sessionprofile.ToolSetWeb, sessionprofile.ToolSetPlanning}, []string{}, []string{"js_exec", "Task", "Skill", "WebSearch", "WebFetch", "Plan"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := sessionprofile.Profile{Execution: "workspace-write", ToolSets: tc.sets, NativeTools: tc.native}
			tools, guidance, err := resolver.tools(t.Context(), profile, &applicationCapabilities{})
			if err != nil || guidance != "" {
				t.Fatalf("tools = %v, guidance = %q, err = %v", tools, guidance, err)
			}
			var names []string
			for _, entry := range tools {
				names = append(names, entry.Definition().Name)
				if js, ok := entry.(*codemode.Tool); ok && (js.Sandbox != nil) != tc.fileSource {
					t.Fatal("Code Mode file authority disagrees with native selection")
				}
			}
			if !slices.Equal(names, tc.want) {
				t.Fatalf("model tools = %v, want %v", names, tc.want)
			}
		})
	}
}
