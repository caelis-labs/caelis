package toolbinding

import (
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/filesystem"
)

// MediaRequirement recognizes native readers through the runtime wrapper.
// A tool name alone does not imply a capability requirement.
func MediaRequirement(candidate tool.Tool) model.Capability {
	switch t := candidate.(type) {
	case *filesystem.ViewImageTool:
		return model.CapabilityImageInput
	case *filesystem.ListenTool:
		return model.CapabilityAudioInput
	case interface{ RuntimeMediaRequirement(Token) model.Capability }:
		return t.RuntimeMediaRequirement(Token{})
	}
	return ""
}

// HideMediaReader applies the producing model's capabilities to native readers.
func HideMediaReader(candidate tool.Tool, llm model.LLM) bool {
	requirement := MediaRequirement(candidate)
	if requirement == "" {
		return false
	}
	caps, _ := model.CapabilitiesOf(llm)
	return requirement == model.CapabilityImageInput && !caps.ImageInput || requirement == model.CapabilityAudioInput && !caps.AudioInput
}
