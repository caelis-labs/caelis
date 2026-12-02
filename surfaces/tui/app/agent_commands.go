package tuiapp

import (
	"strings"

	"github.com/caelis-labs/caelis/control/agentbinding"
)

func agentProfileCommandDetail(status agentbinding.HandleStatus) string {
	description := strings.TrimSpace(status.Definition.Description)
	if strings.TrimSpace(status.Binding.ProfileID) == "" {
		return strings.Join(compactNonEmpty([]string{description, "unbound · configure with /team"}), " · ")
	}
	target := firstNonEmpty(strings.TrimSpace(status.Profile.DisplayName), strings.TrimSpace(status.Binding.ProfileID))
	if effort := strings.TrimSpace(status.Binding.Effort); effort != "" {
		target += " [" + effort + "]"
	}
	return strings.Join(compactNonEmpty([]string{description, target}), " · ")
}
