package configstore

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelprofile/builder"
	"github.com/caelis-labs/caelis/control/workspacetrust"
)

func TestSparseProviderRoundTrip(t *testing.T) {
	doc := currentValidationFixture()
	cfg := &doc.Models.Configs[0]
	cfg.MaxOutputTok = 0
	cfg.ContextWindowTokens = 258400
	cfg.WorkingWindowTokens = 120000
	cfg.ImageInput = boolPtr(false)
	cfg.AudioInput = boolPtr(false)
	cfg.SpeedModes = []modelcatalog.SpeedMode{}
	profile, err := builder.FromProvider(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	doc.ModelProfiles.Profiles[0] = profile
	doc.WorkspaceTrust = workspacetrust.Configuration{t.TempDir(): workspacetrust.Trusted, t.TempDir(): workspacetrust.Untrusted}
	raw := mustMarshalLegacyTestValue(t, doc)
	raw = bytes.Replace(raw, []byte(`"configs":[{`), []byte(`"configs":[{"extra":{"enabled":false,"counter":9007199254740993},`), 1)
	raw = bytes.Replace(raw, []byte(`"schema_version":2`), []byte(`"schema_version":2,"zzz":[],"memory":{"retired":true}`), 1)
	s := New(t.TempDir())
	if err := os.WriteFile(s.Path(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		loaded, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		m := loaded.Models.Configs[0]
		if m.MaxOutputTok != 4096 || m.WorkingWindow() != 120000 || m.ImageInput == nil || *m.ImageInput || m.AudioInput == nil || *m.AudioInput || m.SpeedModes == nil || len(m.SpeedModes) > 0 {
			t.Fatalf("saved limits changed: %+v", m)
		}
		if !reflect.DeepEqual(loaded.ModelProfiles.Profiles[0], profile) || !reflect.DeepEqual(loaded.AgentBindings, Normalize(doc).AgentBindings) || !reflect.DeepEqual(loaded.WorkspaceTrust, doc.WorkspaceTrust) {
			t.Fatalf("changed profile, roles or trust: %+v", loaded)
		}
		if _, err = s.CompareAndSave(t.Context(), loaded); err != nil {
			t.Fatal(err)
		}
		saved, err := os.ReadFile(s.Path())
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{`"display_name":`, `"effort": {`, `"speed":`, `"memory":`} {
			if bytes.Contains(saved, []byte(key)) {
				t.Fatalf("unnecessary %s: %s", key, saved)
			}
		}
		for _, key := range []string{`"enabled": false`, `9007199254740993`, `"zzz": []`, `"max_output_tokens": 4096`, `"speed_modes": []`} {
			if !bytes.Contains(saved, []byte(key)) {
				t.Fatalf("lost %s: %s", key, saved)
			}
		}
		if bytes.LastIndex(saved, []byte("\n  \"")) != bytes.Index(saved, []byte("\n  \"workspace_trust\"")) {
			t.Fatal("trust not last")
		}
	}
}

func TestSparsePreservesExplicitProfileDifferencesAndEmptyCapabilities(t *testing.T) {
	doc := currentValidationFixture()
	m := &doc.Models.Configs[0]
	m.ReasoningMode = "none"
	m.ReasoningLevels = []string{}
	m.DefaultReasoningEffort = ""
	m.MaxOutputTok = 7123
	p := &doc.ModelProfiles.Profiles[0]
	p.DisplayName = "My label"
	s := New(t.TempDir())
	if _, err := s.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg := got.Models.Configs[0]
	if cfg.ReasoningMode != "none" || cfg.ReasoningLevels == nil || len(cfg.ReasoningLevels) != 0 || cfg.MaxOutputTok != 7123 || !reflect.DeepEqual(got.ModelProfiles.Profiles[0], Normalize(doc).ModelProfiles.Profiles[0]) {
		t.Fatalf("explicit differences changed: %+v", got)
	}
}

func TestLegacyDiscoveryCompactedAfterBindingMigration(t *testing.T) {
	legacy := migrationFixture()
	legacy.WorkspaceTrust = workspacetrust.Configuration{t.TempDir(): workspacetrust.Untrusted}
	s := New(t.TempDir())
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		doc, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(doc.WorkspaceTrust, legacy.WorkspaceTrust) || doc.Models.Configs[0].MaxOutputTok != 4096 {
			t.Fatalf("legacy decisions changed: %+v", doc)
		}
		p := findProfileByRemoteModel(t, doc.ModelProfiles, "Opus-V4")
		if wire, ok := p.WireEffort("xhigh"); !ok || wire != "very-high" || p.Effort.ACPConfigID != "thought_level" || p.Backend.ACP.SessionDefaults["mode"] != "code" {
			t.Fatalf("lost negotiated selectors: %+v", p)
		}
		for _, d := range doc.ExternalAgents.Discoveries {
			if len(d.Models)+len(d.ConfigOptions) != 0 || d.SelectedModelID == "" {
				t.Fatalf("bad snapshot: %+v", d)
			}
		}
	}
}

func TestSparseExtensionsFollowSurvivingRecordsOnly(t *testing.T) {
	s := New(t.TempDir())
	remove, keep := t.TempDir(), t.TempDir()
	raw := mustMarshalLegacyTestValue(t, object{
		"schema_version": 2,
		"ui":             object{"new_ui_setting": false},
		"policy_rules": []object{
			{"id": "Case", "revoked": true, "future": "removed"},
			{"id": "case", "revoked": true, "future": "kept"},
		},
		"workspace_trust": object{remove: "trusted", keep: "untrusted"},
	})
	if err := os.WriteFile(s.Path(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	doc, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.PolicyRules = doc.PolicyRules[1:]
	delete(doc.WorkspaceTrust, remove)
	if _, err := s.CompareAndSave(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte(`"removed"`)) || bytes.Contains(saved, []byte(`"trusted"`)) || !bytes.Contains(saved, []byte(`"future": "kept"`)) || !bytes.Contains(saved, []byte(`"new_ui_setting": false`)) || !bytes.Contains(saved, []byte(`"untrusted"`)) {
		t.Fatalf("extensions crossed identity or restored deleted data: %s", saved)
	}
}
