package configstore

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelprofile"
)

type object = map[string]any

func decodeObject(data []byte) (object, error) {
	var obj object
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	err := d.Decode(&obj)
	return obj, err
}

func discardDiscoveryCandidates(doc *AppConfig) {
	doc.ExternalAgents.Discoveries = slices.Clone(doc.ExternalAgents.Discoveries)
	for i := range doc.ExternalAgents.Discoveries {
		d := &doc.ExternalAgents.Discoveries[i]
		d.Models = nil
		d.ConfigOptions = nil
	}
}

// encodeConfig runs only after full validation. Keep the Control document
// complete and compact only the private on-disk representation.
func encodeConfig(doc AppConfig, previous []byte, catalog *modelcatalog.Store) ([]byte, error) {
	discardDiscoveryCandidates(&doc)
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	root, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	if len(previous) > 0 {
		old, err := decodeObject(previous)
		if err != nil {
			return nil, err
		}
		for key := range old {
			switch strings.ToLower(key) {
			case "memory", "agent_roster", "delegation", "system_agents":
				delete(old, key)
			}
		}
		// Pre-v2 endpoint profiles can contain inline credentials.
		if models, ok := old["models"].(object); ok {
			delete(models, "profiles")
			delete(models, "connections")
			configs, _ := models["configs"].([]any)
			for _, row := range configs {
				cfg, _ := row.(object)
				delete(cfg, "profile_id")
			}
		}
		preserveExtensions(root, old, reflect.TypeFor[AppConfig]())
	}
	if err := omitProviderDefaults(root, doc, catalog); err != nil {
		return nil, err
	}
	return marshalWithTrustLast(root)
}

func omitProviderDefaults(root object, doc AppConfig, catalog *modelcatalog.Store) error {
	defaults := providerDefaults(doc, catalog)
	profiles, _ := root["model_profiles"].(object)["profiles"].([]any)
	for i, p := range doc.ModelProfiles.Profiles {
		if p.Kind() != modelprofile.BackendProvider {
			continue
		}
		fresh, ok := defaults[p.Backend.Provider.ModelConfigID]
		if !ok {
			continue
		}
		wire := profiles[i].(object)
		if p.DisplayName == fresh.DisplayName {
			delete(wire, "display_name")
		}
		for key, value := range map[string]any{"effort": fresh.Effort, "speed": fresh.Speed} {
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			expected, err := decodeObject(encoded)
			if err != nil {
				return err
			}
			if reflect.DeepEqual(wire[key], expected) {
				delete(wire, key)
			}
		}
	}
	return nil
}

func marshalWithTrustLast(root object) ([]byte, error) {
	// Map keys are sorted by encoding/json. Append trust explicitly so even
	// future top-level extensions sort before the workspace decisions.
	trust := root["workspace_trust"]
	delete(root, "workspace_trust")
	data, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	if trust != nil {
		decisions, err := json.Marshal(trust)
		if err != nil {
			return nil, err
		}
		data = append(data[:len(data)-1], `,"workspace_trust":`...)
		data = append(data, decisions...)
		data = append(data, '}')
	}
	var out bytes.Buffer
	err = json.Indent(&out, data, "", "  ")
	return out.Bytes(), err
}

// Only unknown struct members survive from the previous revision. Known
// fields (including removed credentials), dynamic map keys and deleted rows
// are owned by the new snapshot. Never join reordered arrays by position.
func preserveExtensions(next, old any, t reflect.Type) {
	if next == nil || old == nil {
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		dst, ok := next.(object)
		if !ok {
			return
		}
		src, _ := old.(object)
		fields := make(map[string]reflect.Type)
		for field := range t.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" {
				name = field.Name
			}
			fields[strings.ToLower(name)] = field.Type
		}
		for k, v := range src {
			if child, known := fields[strings.ToLower(k)]; known {
				// An omitzero value struct can still contain fields introduced by
				// another writer. Never recreate an absent pointer, list or map.
				if dst[k] == nil && child.Kind() == reflect.Struct {
					extra := object{}
					preserveExtensions(extra, v, child)
					if len(extra) > 0 {
						dst[k] = extra
					}
					continue
				}
				preserveExtensions(dst[k], v, child)
			} else if _, exists := dst[k]; !exists {
				dst[k] = v
			}
		}
	case reflect.Map:
		dst, _ := next.(object)
		src, _ := old.(object)
		for k, v := range dst {
			preserveExtensions(v, src[k], t.Elem())
		}
	case reflect.Slice:
		dst, _ := next.([]any)
		src, _ := old.([]any)
		if len(dst) == 0 || len(src) == 0 {
			return
		}
		index := make(map[string]any)
		for _, v := range src {
			if k := recordKey(v); k != "" {
				index[k] = v
			}
		}
		for _, v := range dst {
			preserveExtensions(v, index[recordKey(v)], t.Elem())
		}
	}
}

func recordKey(v any) string {
	row, _ := v.(object)
	if id, ok := row["connection_id"].(string); ok && row["id"] == nil {
		cwd, _ := row["cwd"].(string)
		fingerprint, _ := row["launch_fingerprint"].(string)
		selected, _ := row["selected_model_id"].(string)
		return strings.Join([]string{id, fingerprint, cwd, selected}, "\x00")
	}
	for _, key := range []string{"id", "handle", "canonical", "level", "name"} {
		if id, ok := row[key].(string); ok && id != "" {
			return key + "=" + id
		}
	}
	return ""
}
