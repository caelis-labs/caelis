package gatewayapp

import (
	"testing"

	"github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/internal/controlassembly"
)

func TestApplicationACPPreparationKeepsExternalSessionOptions(t *testing.T) {
	resolver := &applicationTurnResolver{}
	cfg := controlassembly.AgentConfig{
		MCPGrant: applicationACPGrant{},
		SessionOptions: agents.SessionOptions{
			ModelID: "gemini-4-hydrogen", ReasoningEffortConfigID: "thought_level",
			ConfigValues: map[string]string{"thought_level": "medium"},
		},
	}
	got, err := resolver.prepareACPEndpoint(t.Context(), "remote-session", cfg)
	if err != nil || got.ModelID != cfg.SessionOptions.ModelID ||
		got.ReasoningEffortConfigID != "thought_level" || got.ConfigValues["thought_level"] != "medium" {
		t.Fatalf("prepare external controller = %+v, %v", got, err)
	}
}
