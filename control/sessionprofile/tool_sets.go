package sessionprofile

import (
	"fmt"
	"slices"
)

// ToolSet identifies an optional collection of model tools for an explicit Profile.
type ToolSet string

const (
	// ToolSetFS enables workspace file tools and file-backed Code Mode.
	ToolSetFS ToolSet = "fs"
	// ToolSetShell enables the workspace command tool.
	ToolSetShell ToolSet = "shell"
	// ToolSetWeb enables public URL fetching and provider-native web search.
	ToolSetWeb ToolSet = "web"
	// ToolSetPlanning enables the Turn's Plan tool.
	ToolSetPlanning ToolSet = "planning"
	// ToolSetArtifacts enables workspace resource import and artifact publication.
	ToolSetArtifacts ToolSet = "artifacts"
	// ToolSetCollaboration enables the Session's model-facing participant tools.
	ToolSetCollaboration ToolSet = "collaboration"
	// ToolSetComputerUse selects Core's paired Desktop World MCP and Skill.
	ToolSetComputerUse ToolSet = "computer_use"
)

// HasToolSet resolves an optional set from the desired profile. An omitted
// selection preserves the tool sets offered before explicit selection.
func (p Profile) HasToolSet(set ToolSet) bool {
	_, available, legacyDefault := p.toolSetAvailability(set)
	if !available {
		return false
	}
	if p.ToolSets != nil {
		return slices.Contains(p.ToolSets, set)
	}
	return legacyDefault
}

func (p Profile) toolSetAvailability(set ToolSet) (known, available, legacyDefault bool) {
	switch set {
	case ToolSetWeb, ToolSetPlanning:
		return true, true, false
	case ToolSetCollaboration, ToolSetComputerUse:
		return true, true, true
	case ToolSetFS, ToolSetShell, ToolSetArtifacts:
		return true, p.Execution == "workspace-write", true
	default:
		return false, false, false
	}
}

func (p Profile) validateToolSets() error {
	seen := make(map[ToolSet]bool, len(p.ToolSets))
	for _, set := range p.ToolSets {
		known, available, _ := p.toolSetAvailability(set)
		if !known {
			return fmt.Errorf("%w: unknown tool set %q", ErrInvalid, set)
		}
		if seen[set] {
			return fmt.Errorf("%w: duplicate tool set %q", ErrInvalid, set)
		}
		if !available {
			return fmt.Errorf("%w: tool set %q requires workspace-write execution", ErrInvalid, set)
		}
		seen[set] = true
	}
	return nil
}
