package sessionprofile

import (
	"fmt"
	"slices"
)

// ToolSet identifies an optional collection of model tools for an explicit Profile.
type ToolSet string

const (
	// ToolSetNative enables the SDK workspace tools selected by native_tools.
	ToolSetNative ToolSet = "native"
	// ToolSetResources enables workspace resource import and artifact publication tools.
	ToolSetResources ToolSet = "resources"
	// ToolSetCollaboration enables the Session's model-facing participant tools.
	ToolSetCollaboration ToolSet = "collaboration"
)

// HasToolSet resolves an optional set from the desired profile. An omitted
// selection enables the sets available in that profile's execution mode.
func (p Profile) HasToolSet(set ToolSet) bool {
	_, available := p.toolSetAvailability(set)
	return available && (p.ToolSets == nil || slices.Contains(p.ToolSets, set))
}

func (p Profile) toolSetAvailability(set ToolSet) (known, available bool) {
	switch set {
	case ToolSetCollaboration:
		return true, true
	case ToolSetNative, ToolSetResources:
		return true, p.Execution == "workspace-write"
	default:
		return false, false
	}
}

func (p Profile) validateToolSets() error {
	seen := make(map[ToolSet]bool, len(p.ToolSets))
	for _, set := range p.ToolSets {
		known, available := p.toolSetAvailability(set)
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
