package requestmeta

import (
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// HistoryMedia projects prior input for the selected model. It only copies
// changed paths; callers must keep the canonical message for later requests.
func HistoryMedia(message model.Message, caps model.Capabilities) (model.Message, bool) {
	if caps.AudioInput && caps.ImageInput {
		return message, false
	}
	parts, changed := historyParts(message.Parts, caps)
	message.Parts = parts
	return message, changed
}

func historyParts(parts []model.Part, caps model.Capabilities) ([]model.Part, bool) {
	var out []model.Part
	for i, part := range parts {
		switch {
		case part.Media != nil && part.Media.Modality == model.MediaModalityAudio && !caps.AudioInput:
			part = model.NewTextPart("[Historical audio omitted: the current model does not support audio input.]")
		case part.Media != nil && part.Media.Modality == model.MediaModalityImage && !caps.ImageInput:
			part = model.NewTextPart("[Historical image omitted: the current model does not support image input.]")
		case part.ToolResult != nil:
			content, changed := historyParts(part.ToolResult.Content, caps)
			if !changed {
				continue
			}
			result := *part.ToolResult
			result.Content = content
			part.ToolResult = &result
		default:
			continue
		}
		if out == nil {
			out = slices.Clone(parts)
		}
		out[i] = part
	}
	if out == nil {
		return parts, false
	}
	return out, true
}
