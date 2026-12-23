package configstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Frozen pre-retirement v2 configuration, including its Fast default.
const preRefreshCodexFastConfig = `{
  "schema_version": 2,
  "configuration_revision": 1,
  "models": {
    "provider_endpoints": [
      {
        "id": "openai-codex@default",
        "provider": "openai-codex",
        "endpoint_id": "default",
        "base_url": "https://chatgpt.com/backend-api/codex",
        "credential_ref": "codex:default"
      }
    ],
    "configs": [
      {
        "id": "openai-codex@default/openai-codex/gpt-5.6-sol",
        "alias": "openai-codex/gpt-5.6-sol",
        "provider_endpoint_id": "openai-codex@default",
        "model": "gpt-5.6-sol",
        "context_window_tokens": 258400,
        "reasoning_effort": "low",
        "reasoning_levels": [
          "low",
          "medium",
          "high",
          "xhigh",
          "max",
          "ultra"
        ],
        "reasoning_mode": "effort",
        "max_output_tokens": 32768
      }
    ]
  },
  "external_agents": {},
  "model_profiles": {
    "default_profile_id": "provider:openai-codex@default/openai-codex/gpt-5.6-sol",
    "default_effort": "low",
    "default_fast_mode": true,
    "profiles": [
      {
        "id": "provider:openai-codex@default/openai-codex/gpt-5.6-sol",
        "display_name": "openai-codex/gpt-5.6-sol",
        "backend": {
          "provider": {
            "model_config_id": "openai-codex@default/openai-codex/gpt-5.6-sol"
          }
        },
        "effort": {
          "default_effort": "low",
          "choices": [
            {
              "canonical": "low",
              "wire_value": "low"
            },
            {
              "canonical": "medium",
              "wire_value": "medium"
            },
            {
              "canonical": "high",
              "wire_value": "high"
            },
            {
              "canonical": "xhigh",
              "wire_value": "xhigh"
            },
            {
              "canonical": "max",
              "wire_value": "max"
            },
            {
              "canonical": "ultra",
              "wire_value": "ultra"
            }
          ]
        },
        "speed": {
          "default_speed": "standard",
          "choices": [
            {
              "canonical": "standard",
              "wire_value": "default"
            },
            {
              "canonical": "fast",
              "wire_value": "priority"
            }
          ]
        }
      }
    ]
  },
  "agent_bindings": {},
  "sandbox": {},
  "runtime": {
    "approval_mode": "auto-review"
  }
}`

func TestRetiredCodexIsUnavailable(t *testing.T) {
	for _, wire := range []string{preRefreshCodexFastConfig, strings.Replace(preRefreshCodexFastConfig, "    \"default_fast_mode\": true,\n", "", 1)} {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(wire), 0600); err != nil {
			t.Fatal(err)
		}
		store := New(root)
		doc, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Models.Configs)+len(doc.Models.ProviderEndpoints)+len(doc.ModelProfiles.Profiles) != 0 || doc.ModelProfiles.DefaultProfileID != "" || doc.ModelProfiles.DefaultFastMode {
			t.Fatalf("retired configuration: %+v", doc)
		}
		if _, err = store.CompareAndSave(t.Context(), doc); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRetiredCodexMigrationPreservesGatewayAndDropsCredentialWrites(t *testing.T) {
	const gatewayModel = "codex/gpt-6-luna"
	legacy := legacyPersistedModelConfig{
		DefaultAlias: "openai-codex/gpt-6-luna",
		Profiles:     []legacyProviderEndpoint{{Provider: "openai-codex", ID: "old", Token: "do-not-copy"}},
		Configs: []legacyModelConfig{
			{Provider: "openai-codex", Alias: "openai-codex/gpt-6-luna", Model: "gpt-6-luna", Token: "do-not-copy"},
			{Provider: "magpie", Model: gatewayModel, API: "openai_responses", BaseURL: "https://gateway.example/v1"},
		},
	}
	models, profiles, _, writes := migrateLegacyProviders(legacy, &MigrationReport{})
	if len(writes) != 0 || models.DefaultID != "" || len(profiles) != 1 || len(models.Configs) != 1 || models.Configs[0].Model != gatewayModel || len(models.ProviderEndpoints) != 1 || models.ProviderEndpoints[0].Provider != "magpie" {
		t.Fatalf("migration = %+v, profiles=%d writes=%d", models, len(profiles), len(writes))
	}
}
