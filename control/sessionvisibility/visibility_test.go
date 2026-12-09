package sessionvisibility

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func TestSystemManagedSessionClassification(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		metadata map[string]any
		want     bool
	}{
		{name: "nil metadata"},
		{name: "blank marker", metadata: map[string]any{MetadataSystemManagedAgent: "  "}},
		{name: "wrong marker type", metadata: map[string]any{MetadataSystemManagedAgent: true}},
		{name: "subagent", metadata: map[string]any{MetadataSystemManagedAgent: "subagent"}, want: true},
		{name: "guardian", metadata: map[string]any{MetadataSystemManagedAgent: "guardian"}, want: true},
		{name: "legacy profile root", metadata: map[string]any{MetadataSystemManagedAgent: "application"}},
		{name: "legacy profile child", metadata: map[string]any{MetadataSystemManagedAgent: "application", MetadataSystemManagedParent: "parent"}, want: true},
		{name: "retired product", metadata: map[string]any{MetadataSystemManagedAgent: "bot"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := IsSystemManagedMetadata(test.metadata); got != test.want {
				t.Fatalf("IsSystemManagedMetadata() = %v, want %v", got, test.want)
			}
			if got := IsSystemManagedSession(session.Session{Metadata: test.metadata}); got != test.want {
				t.Fatalf("IsSystemManagedSession() = %v, want %v", got, test.want)
			}
			if got := IsSystemManagedSummary(session.SessionSummary{Metadata: test.metadata}); got != test.want {
				t.Fatalf("IsSystemManagedSummary() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestRetiredSessionClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		marker  string
		retired bool
	}{
		{marker: "application"},
		{marker: " Application "},
		{marker: "bot", retired: true},
		{marker: " Bot ", retired: true},
		{marker: "bot-work", retired: true},
		{marker: "subagent"},
		{marker: "guardian"},
		{marker: ""},
	} {
		active := session.Session{Metadata: map[string]any{MetadataSystemManagedAgent: test.marker}}
		if got := IsRetiredSession(active); got != test.retired {
			t.Errorf("IsRetiredSession(%q) = %v, want %v", test.marker, got, test.retired)
		}
	}
}

func TestIsSpawnedSubagentSessionRequiresExactManagedClass(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		metadata map[string]any
		want     bool
	}{
		{name: "subagent", metadata: map[string]any{MetadataSystemManagedAgent: "subagent"}, want: true},
		{name: "subagent normalized", metadata: map[string]any{MetadataSystemManagedAgent: " SubAgent "}, want: true},
		{name: "guardian", metadata: map[string]any{MetadataSystemManagedAgent: "guardian"}},
		{name: "ordinary", metadata: nil},
		{name: "legacy child", metadata: map[string]any{MetadataSystemManagedAgent: "application", MetadataSystemManagedParent: "parent", MetadataSystemManagedTask: "task"}, want: true},
		{name: "legacy parent-only ownership", metadata: map[string]any{MetadataSystemManagedAgent: "application", MetadataSystemManagedParent: "parent"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := IsSpawnedSubagentSession(session.Session{Metadata: test.metadata}); got != test.want {
				t.Fatalf("IsSpawnedSubagentSession() = %v, want %v", got, test.want)
			}
		})
	}
}
