package session

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/tidwall/gjson"
)

const (
	EventNoticeKindCompact       = "compact"
	EventNoticeKindCompactFailed = "compact_failed"
)

// EventNotice is the structured notice payload for one transient notice event.
type EventNotice struct {
	Level string         `json:"level,omitempty"`
	Text  string         `json:"text,omitempty"`
	Kind  string         `json:"kind,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

// EventLifecycle is the structured lifecycle payload for one runtime event.
type EventLifecycle struct {
	Status string         `json:"status,omitempty"`
	Reason string         `json:"reason,omitempty"`
	Meta   map[string]any `json:"meta,omitempty"`
}

// LifecycleStatusContextCompacting marks the transient interval in which the
// Runtime is generating a context checkpoint. It is not a durable checkpoint
// or a terminal Turn lifecycle state.
const LifecycleStatusContextCompacting = "context_compacting"

// ToolOutcome is the immutable disposition of one returned or interrupted call.
type ToolOutcome string

const (
	ToolOutcomeSucceeded ToolOutcome = "succeeded"
	ToolOutcomeFailed    ToolOutcome = "failed"
	ToolOutcomeUnknown   ToolOutcome = "unknown_outcome"
)

// ToolProcessingFailure records a presentation failure separately from effect outcome.
type ToolProcessingFailure struct {
	Phase string `json:"phase"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

// EventTool is the durable SDK tool-execution payload for one tool call or
// result event. Input decodes numbers as json.Number so observation tokens
// survive durable reload; Output and other open maps retain their established decoding.
// ACP wire shapes are derived from this payload by surface projectors; they are
// not the storage contract.
type EventTool struct {
	ProcessingFailure *ToolProcessingFailure `json:"processing_failure,omitempty"`
	// Parent identifies an actual nested host call, independently of display metadata.
	// Execution identifies this occurrence, independently of a reused protocol ID.
	Execution tool.InvocationContext `json:"execution,omitempty"`
	// BatchID identifies the frozen model call batch; nested calls have no batch.
	BatchID string        `json:"batch_id,omitempty"`
	Binding *tool.Binding `json:"binding,omitempty"`
	// Result is the complete returned value; Message carries the checked model view.
	Result    *tool.Result     `json:"result,omitempty"`
	Outcome   ToolOutcome      `json:"outcome,omitempty"`
	Error     string           `json:"error,omitempty"`
	ErrorCode string           `json:"error_code,omitempty"`
	Parent    *EventParentTool `json:"parent,omitempty"`
	// ProposedCall is the original model proposal; it is evidence, never dispatch authority.
	ProposedCall *model.ToolCall `json:"proposed_call,omitempty"`
	ID           string          `json:"id,omitempty"`
	// Discovery marks a successful Runtime directory lookup for restoring MCP bindings.
	Discovery bool `json:"discovery,omitempty"`
	// ResultIncludesReceipt preserves the display layout of historical callback results.
	ResultIncludesReceipt bool                `json:"result_includes_receipt,omitempty"`
	Name                  string              `json:"name,omitempty"`
	Kind                  string              `json:"kind,omitempty"`
	Title                 string              `json:"title,omitempty"`
	Status                string              `json:"status,omitempty"`
	Input                 map[string]any      `json:"input,omitempty"`
	Output                map[string]any      `json:"output,omitempty"`
	Content               []EventToolContent  `json:"content,omitempty"`
	Locations             []EventToolLocation `json:"locations,omitempty"`
}

// UnmarshalJSON preserves numeric tokens only in the observed tool input. The
// rest of the payload retains ordinary json.Unmarshal decoding semantics.
func (t *EventTool) UnmarshalJSON(data []byte) error {
	type toolAlias EventTool
	var decoded toolAlias
	// Shadow Input so the ordinary decoder never converts its numbers to
	// float64 (which can reject a valid JSON number such as 1e1000).
	fields := struct {
		*toolAlias
		Input              json.RawMessage `json:"input"`
		Result             json.RawMessage `json:"result"`
		LegacyResultFormat string          `json:"result_format"`
	}{toolAlias: &decoded}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields.Input) > 0 && string(fields.Input) != "null" {
		decoder := json.NewDecoder(bytes.NewReader(fields.Input))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded.Input); err != nil {
			return err
		}
	}
	if len(fields.Result) > 0 && string(fields.Result) != "null" {
		// The outer decoder already verified this raw object. Result owns
		// the content decoder, including number preservation.
		decoded.Result = new(tool.Result)
		if err := decoded.Result.UnmarshalJSON(fields.Result); err != nil {
			return err
		}
		// Until pre-content-only Sessions leave the supported upgrade window, lift
		// their nested receipt fields into the owning event on read.
		var previous struct {
			IsError  bool            `json:"is_error"`
			Metadata json.RawMessage `json:"metadata"`
		}
		if err := json.Unmarshal(fields.Result, &previous); err != nil {
			return err
		}
		if len(previous.Metadata) > 0 {
			// Old tool metadata was arbitrary JSON. Only recognized values contribute.
			var meta struct {
				Callback struct {
					Format string `json:"result_format"`
				} `json:"application_call"`
			}
			_ = json.Unmarshal(previous.Metadata, &meta)
			if fields.LegacyResultFormat == "" {
				fields.LegacyResultFormat = meta.Callback.Format
			}
		}
		if decoded.Outcome == "" && previous.IsError {
			decoded.Outcome = ToolOutcomeFailed
		}
	}
	// Existing logs can carry the former layout marker on the fact or within
	// result.metadata. Normalize both encodings when reading Session history.
	if fields.LegacyResultFormat == "content-v1" {
		decoded.ResultIncludesReceipt = true
	}
	*t = EventTool(decoded)
	return nil
}

// EventToolLocation points at one file location involved in a tool event.
type EventToolLocation struct {
	Path string `json:"path,omitempty"`
	Line *int   `json:"line,omitempty"`
}

// EventToolContent is durable display-oriented tool content. It intentionally
// avoids ACP's content envelope; ACP projectors map it to standard
// tool_call_update content and _meta terminal updates.
type EventToolContent struct {
	Type       string                `json:"type,omitempty"`
	Text       string                `json:"text,omitempty"`
	TerminalID string                `json:"terminal_id,omitempty"`
	Path       string                `json:"path,omitempty"`
	OldText    *string               `json:"old_text,omitempty"`
	NewText    string                `json:"new_text,omitempty"`
	Changes    *[]ProtocolDiffChange `json:"changes,omitempty"`
	Patch      *ProtocolDiffPatch    `json:"patch,omitempty"`
	Meta       map[string]any        `json:"_meta,omitempty"`
}

// EventCompactionContext records typed provenance for the model context shared
// with built-in Runtime compaction. UserEvidence contains Control-projected
// text from actual main-Session user events carried by a system-managed input.
type EventCompactionContext struct {
	UserEvidence []string `json:"user_evidence,omitempty"`
}

// Event is the compact canonical event envelope. Durable model-visible
// messages live in Message. Durable tool execution state lives in Tool. Protocol
// is the ACP projection/control payload and must not be used as the local model
// replay source.
type Event struct {
	ContextEdit             *ContextEditProvenance   `json:"context_edit,omitempty"`
	InputEvidence           *InputEvidence           `json:"input_evidence,omitempty"`
	AuthorizationRevocation *AuthorizationRevocation `json:"authorization_revocation,omitempty"`
	ID                      string                   `json:"id,omitempty"`
	IdempotencyKey          string                   `json:"idempotency_key,omitempty"`
	SessionID               string                   `json:"session_id,omitempty"`
	Seq                     uint64                   `json:"seq,omitempty"`
	Schema                  int                      `json:"schema,omitempty"`
	Type                    EventType                `json:"type,omitempty"`
	Visibility              Visibility               `json:"visibility,omitempty"`
	Time                    time.Time                `json:"time,omitempty"`
	Actor                   ActorRef                 `json:"actor,omitempty"`
	Scope                   *EventScope              `json:"scope,omitempty"`
	ChildOrigin             *EventChildOrigin        `json:"child_origin,omitempty"`
	ApprovalRequestID       string                   `json:"approval_request_id,omitempty"`
	Invocation              *EventInvocation         `json:"invocation,omitempty"`
	ContextUsage            *ContextUsageSnapshot    `json:"context_usage,omitempty"`
	Compaction              *EventCompactionContext  `json:"compaction_context,omitempty"`
	// IntermediateReply marks a published assistant message followed by new
	// input in the same Turn. Its content is durable without ending the Turn.
	IntermediateReply bool `json:"intermediate_reply,omitempty"`
	// MessageID identifies one logical message across transient chunks and its
	// canonical durable event. It is semantic event state, not display metadata.
	MessageID   string            `json:"message_id,omitempty"`
	Message     *model.Message    `json:"message,omitempty"`
	Tool        *EventTool        `json:"tool,omitempty"`
	PlanPayload *EventPlanPayload `json:"plan,omitempty"`
	Notice      *EventNotice      `json:"notice,omitempty"`
	Lifecycle   *EventLifecycle   `json:"lifecycle,omitempty"`
	Approval    *ApprovalRecord   `json:"approval,omitempty"`
	Protocol    *EventProtocol    `json:"protocol,omitempty"`
	Text        string            `json:"-"`
	Meta        map[string]any    `json:"_meta,omitempty"`
}

// UnmarshalJSON expands event-local media and preserves numeric tokens in the
// open durable metadata map.
// Typed event fields and other open payloads retain their established decoder
// behavior, except EventTool.Input's own token-preserving decoder. Metadata
// consumers can distinguish an exact json.Number from a
// legacy float64 value that may already have lost integer precision.
func (e *Event) UnmarshalJSON(data []byte) error {
	type eventAlias Event
	var decoded eventAlias
	data, err := expandEventMedia(data)
	if err != nil {
		return err
	}
	fields := struct {
		*eventAlias
		Meta json.RawMessage `json:"_meta"`
	}{eventAlias: &decoded}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields.Meta) > 0 && string(fields.Meta) != "null" {
		decoder := json.NewDecoder(bytes.NewReader(fields.Meta))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded.Meta); err != nil {
			return err
		}
	}
	if decoded.Schema > EventSchemaVersion {
		return &SchemaVersionError{Kind: SchemaKindEvent, From: decoded.Schema, To: EventSchemaVersion, Current: EventSchemaVersion, Detail: "future event schema"}
	}
	if decoded.Approval != nil && decoded.Approval.Schema > ApprovalSchemaVersion {
		return &SchemaVersionError{Kind: SchemaKind("approval"), From: decoded.Approval.Schema, To: ApprovalSchemaVersion, Current: ApprovalSchemaVersion, Detail: "future approval schema"}
	}
	if err := validateCheckpointContract((*Event)(&decoded)); err != nil {
		return err
	}
	// Retire the single-result model wrapper written by routed MCP through
	// v0.84.1. The typed receipt remains readable and replay omits incompatible
	// batches. Remove this reader when these logs leave the resume window.
	if decoded.Type == EventTypeToolResult && decoded.Tool != nil && decoded.Tool.ID != "" && decoded.Tool.Name != "" && decoded.Message != nil && len(decoded.Message.Parts) == 1 {
		result := decoded.Message.Parts[0].ToolResult
		if result != nil && result.Name == "mcp_call" && result.ToolUseID == decoded.Tool.ID && decoded.Tool.Name != result.Name {
			route := gjson.GetBytes(data, "tool.model_call")
			if route.Get("name").String() == result.Name && route.Get("id").String() == result.ToolUseID {
				decoded.Message = nil
			}
		}
	}
	*e = Event(decoded)
	return nil
}

// NoticeOf returns the structured notice carried by one event, if any.
func NoticeOf(event *Event) (EventNotice, bool) {
	if event == nil {
		return EventNotice{}, false
	}
	if event.Notice != nil {
		out := *event.Notice
		out.Level = strings.TrimSpace(strings.ToLower(out.Level))
		out.Text = strings.TrimSpace(out.Text)
		out.Kind = strings.TrimSpace(out.Kind)
		out.Meta = CloneState(out.Meta)
		if out.Level != "" && out.Text != "" {
			return out, true
		}
	}
	return EventNotice{}, false
}

// MarkUIOnly annotates one event as UI-only.
func MarkUIOnly(event *Event) *Event {
	if event == nil {
		return nil
	}
	event.Visibility = VisibilityUIOnly
	if event.Type == "" {
		event.Type = EventTypeOf(event)
	}
	return event
}

// MarkNotice annotates one event as one transient runtime notice.
func MarkNotice(event *Event, level string, text string) *Event {
	if event == nil {
		return nil
	}
	event.Notice = &EventNotice{
		Level: strings.TrimSpace(strings.ToLower(level)),
		Text:  strings.TrimSpace(text),
	}
	event.Visibility = VisibilityUIOnly
	if event.Type == "" {
		event.Type = EventTypeNotice
	}
	return event
}

// IsUIOnly reports whether one event is UI-only.
func IsUIOnly(event *Event) bool {
	return event != nil && event.Visibility == VisibilityUIOnly
}

// IsOverlay reports whether one event is transient display overlay state.
func IsOverlay(event *Event) bool {
	return event != nil && event.Visibility == VisibilityOverlay
}

// IsMirror reports whether one event is transcript-only durable state.
func IsMirror(event *Event) bool {
	return event != nil && event.Visibility == VisibilityMirror
}

// IsJournal reports whether one event is durable execution-control state.
func IsJournal(event *Event) bool {
	return event != nil && event.Visibility == VisibilityJournal
}

// IsNotice reports whether one event carries one structured notice.
func IsNotice(event *Event) bool {
	_, ok := NoticeOf(event)
	return ok
}

// EventText returns the display text carried by one event. Durable
// model-visible events should keep full Message payloads; ACP content remains a
// protocol projection source for protocol-native events.
func EventText(event *Event) string {
	if event == nil {
		return ""
	}
	if event.Message != nil {
		if text := event.Message.TextContent(); text != "" {
			return text
		}
	}
	if event.Text != "" {
		return event.Text
	}
	if event.Notice != nil {
		if text := strings.TrimSpace(event.Notice.Text); text != "" {
			return text
		}
	}
	if update := ProtocolUpdateOf(event); update != nil {
		return textFromProtocolContent(update.Content)
	}
	return ""
}

// EventMessageID returns the stable identity of the logical message carried by
// an event. Typed identity is authoritative; protocol-native inputs retain a
// compatibility fallback for ACP narrative chunks that predate MessageID.
func EventMessageID(event *Event) string {
	if event == nil {
		return ""
	}
	if messageID := event.MessageID; messageID != "" {
		return messageID
	}
	update := ProtocolUpdateOf(event)
	if !protocolUpdateCarriesMessageIdentity(update) {
		return ""
	}
	return update.MessageID
}

// EventDisplayText returns the user-visible text for display-only consumers
// such as generated session titles. It preserves EventText's model-visible
// fallback order when no display override is present.
func EventDisplayText(event *Event) string {
	if event == nil {
		return ""
	}
	if communication := ProtocolAgentCommunicationOf(event); communication != nil {
		return communication.Text
	}
	if event.Text != "" {
		return event.Text
	}
	return EventText(event)
}

// CanonicalizeEvent returns a normalized event copy. It preserves the canonical
// Message/Tool durable state and removes redundant ACP projection content when
// the canonical state already carries the same fact.
func CanonicalizeEvent(event *Event) *Event {
	out := CloneEvent(event)
	if out == nil {
		return nil
	}
	if out.Type == "" {
		out.Type = EventTypeOf(out)
	}
	out.MessageID = EventMessageID(out)
	if out.Tool != nil {
		removeToolProjectionProtocol(out)
	}
	if out.Message != nil {
		removeModelProjectionContent(out)
		return out
	}
	ensureProtocolText(out)
	return out
}
