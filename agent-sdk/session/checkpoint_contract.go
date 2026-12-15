package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// CheckpointMetadataKey is the canonical checkpoint metadata namespace.
const CheckpointMetadataKey = "compact"

// CheckpointPurpose distinguishes compression from an arbitrary durable view.
type CheckpointPurpose string

const (
	CheckpointSummary     CheckpointPurpose = "compaction_summary"
	CheckpointReplacement CheckpointPurpose = "context_replacement"
)

// CheckpointData is the persisted coverage and replacement contract. Session
// owns its encoding; Runtime owns generation, validation and commit ordering.
type CheckpointData struct {
	Purpose              CheckpointPurpose `json:"purpose,omitempty"`
	SourceStamp          string            `json:"source_stamp,omitempty"`
	ReplacementMessages  []model.Message   `json:"replacement_messages,omitempty"`
	Revision             int               `json:"revision,omitempty"`
	ContractVersion      int               `json:"contract_version,omitempty"`
	SummarizedThroughID  string            `json:"summarized_through_id,omitempty"`
	SummarizedThroughSeq uint64            `json:"summarized_through_seq,omitempty"`
	Generator            string            `json:"generator,omitempty"`
	Trigger              string            `json:"trigger,omitempty"`
	SourceEventCount     int               `json:"source_event_count,omitempty"`
	TotalTokens          int               `json:"total_tokens,omitempty"`
	ContextWindowTokens  int               `json:"context_window_tokens,omitempty"`
	// RetainedInputIDs identifies covered input events replayed immediately after
	// the summary, in source order. Their original events own content and origin.
	RetainedInputIDs []string `json:"retained_input_ids,omitempty"`
	// DiscoveredTools retains old checkpoint data for read-only history.
	// Runtime never writes or uses it for invocation eligibility. Remove when
	// the supported Session floor excludes checkpoints containing this field.
	DiscoveredTools []string `json:"discovered_tools,omitempty"`
}

// CheckpointDataFromEvent decodes current and supported legacy metadata forms.
func CheckpointDataFromEvent(event *Event) (CheckpointData, bool) {
	if event == nil || event.Meta == nil {
		return CheckpointData{}, false
	}
	raw, ok := event.Meta[CheckpointMetadataKey]
	if !ok {
		return CheckpointData{}, false
	}
	switch typed := raw.(type) {
	case CheckpointData:
		if typed.ContractVersion < 0 {
			return CheckpointData{}, false
		}
		return normalizeCheckpointData(typed), true
	case map[string]any:
		var out CheckpointData
		open := make(map[string]any, len(typed))
		for key, value := range typed {
			open[key] = value
		}
		for _, key := range compactIntegerKeys() {
			delete(open, key)
		}
		buf, err := json.Marshal(open)
		if err != nil || json.Unmarshal(buf, &out) != nil {
			return CheckpointData{}, false
		}
		if !decodeCompactIntegers(typed, &out) {
			return CheckpointData{}, false
		}
		return normalizeCheckpointData(out), true
	default:
		return CheckpointData{}, false
	}
}

// CheckpointDataValue encodes the canonical metadata without request-local authority.
func CheckpointDataValue(in CheckpointData) map[string]any {
	in = normalizeCheckpointData(in)
	out := make(map[string]any)
	if in.Purpose != "" {
		out["purpose"] = string(in.Purpose)
	}
	if in.SourceStamp != "" {
		out["source_stamp"] = in.SourceStamp
	}
	if in.ReplacementMessages != nil {
		raw, _ := json.Marshal(in.ReplacementMessages)
		var messages any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		_ = dec.Decode(&messages)
		out["replacement_messages"] = messages
	}
	if in.Revision != 0 {
		out["revision"] = strconv.Itoa(in.Revision)
	}
	if in.ContractVersion != 0 {
		out["contract_version"] = strconv.Itoa(in.ContractVersion)
	}
	if in.SummarizedThroughID != "" {
		out["summarized_through_id"] = in.SummarizedThroughID
	}
	if in.SummarizedThroughSeq != 0 {
		out["summarized_through_seq"] = strconv.FormatUint(in.SummarizedThroughSeq, 10)
	}
	if in.Generator != "" {
		out["generator"] = in.Generator
	}
	if in.Trigger != "" {
		out["trigger"] = in.Trigger
	}
	if in.SourceEventCount != 0 {
		out["source_event_count"] = strconv.Itoa(in.SourceEventCount)
	}
	if in.TotalTokens != 0 {
		out["total_tokens"] = strconv.Itoa(in.TotalTokens)
	}
	if in.ContextWindowTokens != 0 {
		out["context_window_tokens"] = strconv.Itoa(in.ContextWindowTokens)
	}
	if len(in.RetainedInputIDs) > 0 {
		out["retained_input_ids"] = slices.Clone(in.RetainedInputIDs)
	}
	if len(in.DiscoveredTools) > 0 {
		out["discovered_tools"] = append([]string(nil), in.DiscoveredTools...)
	}
	return out
}

func compactIntegerKeys() []string {
	return []string{
		"revision", "contract_version", "summarized_through_seq",
		"source_event_count", "total_tokens", "context_window_tokens",
	}
}

func decodeCompactIntegers(values map[string]any, out *CheckpointData) bool {
	if out == nil {
		return false
	}
	for _, field := range []struct {
		key    string
		target *int
	}{
		{key: "revision", target: &out.Revision},
		{key: "contract_version", target: &out.ContractVersion},
		{key: "source_event_count", target: &out.SourceEventCount},
		{key: "total_tokens", target: &out.TotalTokens},
		{key: "context_window_tokens", target: &out.ContextWindowTokens},
	} {
		value, ok := values[field.key]
		if !ok {
			continue
		}
		parsed, err := compactUint64(value)
		if err != nil || parsed > math.MaxInt {
			return false
		}
		*field.target = int(parsed)
	}
	if value, ok := values["summarized_through_seq"]; ok {
		parsed, err := compactUint64(value)
		if err != nil {
			return false
		}
		out.SummarizedThroughSeq = parsed
	}
	return true
}

func compactUint64(value any) (uint64, error) {
	switch typed := value.(type) {
	case string:
		parsed, err := strconv.ParseUint(typed, 10, 64)
		if err != nil || strconv.FormatUint(parsed, 10) != typed {
			return 0, fmt.Errorf("invalid uint64 decimal")
		}
		return parsed, nil
	case json.Number:
		return compactUint64(typed.String())
	case uint64:
		return typed, nil
	case uint:
		return uint64(typed), nil
	case uint32:
		return uint64(typed), nil
	case int:
		if typed >= 0 {
			return uint64(typed), nil
		}
	case int64:
		if typed >= 0 {
			return uint64(typed), nil
		}
	case int32:
		if typed >= 0 {
			return uint64(typed), nil
		}
	case float64:
		if typed >= 0 && typed <= 1<<53-1 && math.Trunc(typed) == typed {
			return uint64(typed), nil
		}
	}
	return 0, fmt.Errorf("invalid non-negative integer %T", value)
}

func normalizeCheckpointData(in CheckpointData) CheckpointData {
	if in.ReplacementMessages != nil {
		in.ReplacementMessages = model.CloneMessages(in.ReplacementMessages)
		if in.ReplacementMessages == nil {
			in.ReplacementMessages = []model.Message{}
		}
	}
	in.SummarizedThroughID = strings.TrimSpace(in.SummarizedThroughID)
	in.Generator = strings.TrimSpace(in.Generator)
	in.Trigger = strings.TrimSpace(in.Trigger)
	if in.ContractVersion < 0 {
		in.ContractVersion = 0
	}
	if in.SourceEventCount < 0 {
		in.SourceEventCount = 0
	}
	in.RetainedInputIDs = slices.Clone(in.RetainedInputIDs)
	in.DiscoveredTools = normalizeDiscoveredTools(in.DiscoveredTools)
	return in
}

func normalizeDiscoveredTools(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// CoversPrefix reports whether this checkpoint explicitly bounds its covered
// sequence. Legacy checkpoints without coverage use their physical position.
func (d CheckpointData) CoversPrefix() bool {
	return (d.ContractVersion == 1 || d.ContractVersion == 2) && d.SummarizedThroughSeq > 0
}
