package runtime

import (
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func sameCompactionModel(left, right model.LLM) bool {
	if left == nil || right == nil {
		return false
	}
	leftProvider, leftModel := compactionModelIdentity(left)
	rightProvider, rightModel := compactionModelIdentity(right)
	// A frozen summary may omit media that a new binding could read, even
	// when both bindings use the same provider and model name.
	a, _ := model.CapabilitiesOf(left)
	b, _ := model.CapabilitiesOf(right)
	return leftProvider != "" && leftProvider == rightProvider && leftModel != "" && leftModel == rightModel &&
		a.AudioInput == b.AudioInput && a.ImageInput == b.ImageInput
}

func compactionModelIdentity(llm model.LLM) (string, string) {
	if llm == nil {
		return "", ""
	}
	provider := ""
	if named, ok := llm.(interface{ ProviderName() string }); ok {
		provider = strings.TrimSpace(named.ProviderName())
	}
	return session.StableInvocationIdentity(provider, strings.TrimSpace(llm.Name()))
}
