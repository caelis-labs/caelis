package sessionvisibility

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const (
	// MetadataSystemManagedAgent marks a product-owned Session that must not be
	// exposed as a user resume target.
	MetadataSystemManagedAgent = "system_managed_agent"
	// MetadataSystemManagedParent preserves the owning parent Session.
	MetadataSystemManagedParent = "system_managed_parent_session_id"
	// MetadataSystemManagedTask preserves the owning Task identity.
	MetadataSystemManagedTask = "system_managed_task_id"
	// SystemManagedAgentSubagent is the recognized product-owned Session class
	// created by Spawn. These Sessions remain addressable participants but must
	// not receive nested Spawn authority.
	SystemManagedAgentSubagent = "subagent"
	// SystemManagedAgentParticipant identifies a direct participant with a
	// parent Session and no Spawn Task.
	SystemManagedAgentParticipant = "participant"
)

// IsSystemManagedMetadata reports whether product Session metadata marks a
// Session as system-managed. The legacy application marker covered both root
// and child Sessions. Only children retain that visibility restriction.
func IsSystemManagedMetadata(metadata map[string]any) bool {
	if HasLegacyApplicationMarker(metadata) {
		return metadataString(metadata, MetadataSystemManagedParent) != ""
	}
	return metadataString(metadata, MetadataSystemManagedAgent) != ""
}

// IsSystemManagedSession reports whether a durable Session is product-owned
// and therefore unavailable as a user resume target.
func IsSystemManagedSession(active session.Session) bool {
	return IsSystemManagedMetadata(active.Metadata)
}

// IsSpawnedSubagentSession reports whether a Session is the stable child
// identity created by Spawn rather than an ordinary or other system Session.
func IsSpawnedSubagentSession(active session.Session) bool {
	return strings.EqualFold(metadataString(active.Metadata, MetadataSystemManagedAgent), SystemManagedAgentSubagent) ||
		(HasLegacyApplicationMarker(active.Metadata) && metadataString(active.Metadata, MetadataSystemManagedParent) != "" &&
			metadataString(active.Metadata, MetadataSystemManagedTask) != "")
}

// IsAttachedParticipantSession recognizes direct participants whose durable
// parent association is independent of a Spawn Task.
func IsAttachedParticipantSession(active session.Session) bool {
	metadata := active.Metadata
	return metadataString(metadata, MetadataSystemManagedParent) != "" && metadataString(metadata, MetadataSystemManagedTask) == "" &&
		(strings.EqualFold(metadataString(metadata, MetadataSystemManagedAgent), SystemManagedAgentParticipant) || HasLegacyApplicationMarker(metadata))
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

// HasLegacyApplicationMarker recognizes pre-profile-lifecycle records. Control
// retains this read compatibility while those Sessions are supported. The
// marker distinguishes historical child metadata and detects missing bindings.
func HasLegacyApplicationMarker(metadata map[string]any) bool {
	return strings.EqualFold(metadataString(metadata, MetadataSystemManagedAgent), "application")
}

// IsRetiredSession identifies historical product-owned Sessions whose execution
// owner has been removed. Their durable history is preserved but must never fall
// through to an ordinary workspace Runtime.
func IsRetiredSession(active session.Session) bool {
	switch strings.ToLower(metadataString(active.Metadata, MetadataSystemManagedAgent)) {
	case "bot", "bot-work":
		return true
	default:
		return false
	}
}

// IsSystemManagedSummary reports whether a Session directory entry is
// product-owned and therefore excluded from user-facing resume candidates.
func IsSystemManagedSummary(summary session.SessionSummary) bool {
	return IsSystemManagedMetadata(summary.Metadata)
}
