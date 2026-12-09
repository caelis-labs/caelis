package controller

import "testing"

func TestModelConfigRemainsAnIndependentReconnectOption(t *testing.T) {
	options := []ControllerConfigOption{
		{ID: "parallel_tools", Type: "boolean", Category: "model_config", CurrentValue: "true"},
		{ID: "model_context", Type: "select", Category: "model_config", CurrentValue: "large"},
	}
	got := controllerReconnectConfigFromState(options, nil, "")
	if got.model != "" || len(got.options) != 2 ||
		got.options[0] != (controllerReconnectOption{id: "parallel_tools", kind: "boolean", value: "true"}) ||
		got.options[1] != (controllerReconnectOption{id: "model_context", kind: "select", value: "large"}) {
		t.Fatalf("model_config was promoted or lost: %+v", got)
	}
	options = append(options, ControllerConfigOption{ID: "chosen", Type: "select", Category: "model", CurrentValue: "real-model"})
	got = controllerReconnectConfigFromState(options, nil, "")
	if got.model != "real-model" || len(got.options) != 2 {
		t.Fatalf("model selection did not preserve independent options: %+v", got)
	}
}
