package providers

import "github.com/caelis-labs/caelis/agent-sdk/model"

var (
	_ model.CapabilityProvider = (*openAICompatLLM)(nil)
	_ model.CapabilityProvider = (*chatGPTLLM)(nil)
	_ model.CapabilityProvider = (*openAIResponsesLLM)(nil)
	_ model.CapabilityProvider = (*xAIResponsesLLM)(nil)
	_ model.CapabilityProvider = (*anthropicSDKLLM)(nil)
	_ model.CapabilityProvider = (*geminiLLM)(nil)
	_ model.CapabilityProvider = (*ollamaLLM)(nil)
)

// SupportsAudioInput reports whether the wire adapter for api transports
// inline audio input when the configured model declares audio support.
func SupportsAudioInput(api model.APIType) bool {
	switch api {
	case model.APIOpenAI, model.APIOpenAIResponses:
		return true
	default:
		return false
	}
}

func (l *xAIResponsesLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		ImageInput:            l.imageInput,
	}
}

func (l *chatGPTLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	// ChatGPT subscription sharing (/v1/responses) rejects audio input with
	// subscription_sharing_unsupported_capability even when a model's account
	// catalog lists "audio" in input_modalities.
	return model.Capabilities{
		ToolCalls:             true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		ImageInput:            l.imageInput,
	}
}

func (l *openAIResponsesLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		StructuredOutput:      true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		AudioInput:            l.audioInput,
		ImageInput:            l.imageInput,
	}
}

func (l *openAICompatLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		StructuredOutput:      l.options.StructuredOutput != "",
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: l.options.IncludeReasoningContent,
		HostedTools:           l.options.ProviderTools != nil,
		ImageInput:            l.imageInput,
	}
}

func (l *anthropicSDKLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		StructuredOutput:      true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		HostedTools:           true,
		ImageInput:            l.imageInput,
	}
}

func (l *geminiLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		StructuredOutput:      true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		HostedTools:           true,
		ImageInput:            l.imageInput,
	}
}

func (l *ollamaLLM) Capabilities() model.Capabilities {
	if l == nil {
		return model.Capabilities{}
	}
	return model.Capabilities{
		ToolCalls:             true,
		StructuredOutput:      true,
		Streaming:             true,
		ParallelToolCalls:     true,
		ReasoningContinuation: true,
		ImageInput:            l.imageInput,
	}
}
