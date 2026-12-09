package appserver

import (
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
)

func userVisibleSessionSummaries(summaries []session.SessionSummary) []session.SessionSummary {
	if len(summaries) == 0 {
		return nil
	}
	visible := make([]session.SessionSummary, 0, len(summaries))
	for _, summary := range summaries {
		if sessionvisibility.IsSystemManagedSummary(summary) {
			continue
		}
		visible = append(visible, summary)
	}
	visible = session.CloneSessionSummaries(visible)
	for _, summary := range visible {
		stripStorageOnlySessionMetadata(summary.Metadata)
	}
	return visible
}

// stripStorageOnlySessionMetadata removes the legacy schema-5 activation
// marker from a projection-owned clone, not from the durable Session. The
// marker still classifies legacy children and remains readable by older Hosts.
func stripStorageOnlySessionMetadata(metadata map[string]any) {
	if sessionvisibility.HasLegacyApplicationMarker(metadata) && !sessionvisibility.IsSystemManagedMetadata(metadata) {
		delete(metadata, sessionvisibility.MetadataSystemManagedAgent)
	}
}
