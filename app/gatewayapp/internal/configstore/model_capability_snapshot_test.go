package configstore

import (
	"encoding/json"
	"testing"

	"github.com/caelis-labs/caelis/control/modelconfig"
)

func TestModelCapabilityUpgradeDoesNotMutateCallerSnapshot(t *testing.T) {
	models := PersistedModelConfig{Configs: []modelconfig.Config{{Provider: "openai", Model: "gpt-6-sol"}}}
	before, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	upgraded := normalizePersistedModelsForSave(models)
	after, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("normalization changed the caller's uncommitted snapshot")
	}
	if upgraded.Configs[0].ImageInput == nil || !*upgraded.Configs[0].ImageInput || upgraded.Configs[0].ContextWindowTokens <= 0 {
		t.Fatal("upgrade did not reconstruct omitted capabilities")
	}

	audioEnabled := true
	withAudio := PersistedModelConfig{
		ProviderEndpoints: []modelconfig.ProviderEndpointConfig{{
			ID: "custom@responses", Provider: "custom", EndpointID: "responses",
			API: "openai_responses", BaseURL: "https://audio.invalid/v1",
		}},
		Configs: []modelconfig.Config{{
			ProviderEndpointID: "custom@responses",
			Model:              "acme/audio-v1",
			AudioInput:         &audioEnabled,
		}},
	}
	beforeAudio, err := json.Marshal(withAudio)
	if err != nil {
		t.Fatal(err)
	}
	savedAudio := normalizePersistedModelsForSave(withAudio)
	afterAudio, err := json.Marshal(withAudio)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeAudio) != string(afterAudio) {
		t.Fatal("audio normalization mutated caller snapshot")
	}
	if len(savedAudio.Configs) != 1 || savedAudio.Configs[0].AudioInput == nil || !*savedAudio.Configs[0].AudioInput {
		t.Fatalf("saved AudioInput lost: %#v", savedAudio.Configs)
	}
}
