package model

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// APIType identifies the model-provider protocol dialect for one configured
// endpoint.
type APIType string

const (
	// APIOpenAI selects OpenAI's API-key authenticated Responses API.
	APIOpenAI APIType = "openai"
	// APIOpenAIResponses selects a standard Responses-compatible endpoint.
	APIOpenAIResponses APIType = "openai_responses"
	// APIOpenAICompatible selects a Chat Completions-compatible endpoint.
	APIOpenAICompatible    APIType = "openai_compatible"
	APIOpenRouter          APIType = "openrouter"
	APIGemini              APIType = "gemini"
	APIAnthropic           APIType = "anthropic"
	APIAnthropicCompatible APIType = "anthropic_compatible"
	APIDeepSeek            APIType = "deepseek"
	APIMiniMax             APIType = "minimax"
	APIMimo                APIType = "mimo"
	APIVolcengine          APIType = "volcengine"
	APIVolcengineCoding    APIType = "volcengine_coding_plan"
	// APIXAIResponses selects xAI's OpenAI-compatible Responses API dialect.
	APIXAIResponses APIType = "xai_responses"
	APIOllama       APIType = "ollama"
)

// APIChatGPT selects the ChatGPT Responses wire adapter.
const APIChatGPT APIType = "chatgpt"

// AuthType identifies how a model-provider endpoint authenticates.
type AuthType string

const (
	AuthAPIKey      AuthType = "api_key"
	AuthBearerToken AuthType = "bearer_token"
	AuthOAuthToken  AuthType = "oauth_token"
	AuthNone        AuthType = "none"
)

// Role identifies message author type.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ContentPartType identifies one prompt-side multimodal input unit.
type ContentPartType string

const (
	ContentPartText  ContentPartType = "text"
	ContentPartImage ContentPartType = "image"
)

// ContentPart is one user-facing prompt content unit.
type ContentPart struct {
	Type     ContentPartType `json:"type"`
	Text     string          `json:"text,omitempty"`
	MimeType string          `json:"mime_type,omitempty"`
	Data     string          `json:"data,omitempty"`
	FileName string          `json:"file_name,omitempty"`
}

// ToolCall represents one model-emitted tool invocation.
type ToolCall struct {
	ID               string `json:"id,omitempty"`
	Name             string `json:"name,omitempty"`
	Args             string `json:"args,omitempty"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// ToolResponse represents one tool result fed back to the model.
type ToolResponse struct {
	ID     string         `json:"id,omitempty"`
	Name   string         `json:"name,omitempty"`
	Result map[string]any `json:"result,omitempty"`
}

// PartKind identifies one provider-neutral message part.
type PartKind string

const (
	PartKindText       PartKind = "text"
	PartKindReasoning  PartKind = "reasoning"
	PartKindToolUse    PartKind = "tool_use"
	PartKindToolResult PartKind = "tool_result"
	PartKindMedia      PartKind = "media"
	PartKindJSON       PartKind = "json"
	PartKindFileRef    PartKind = "file_ref"
)

// ReasoningVisibility indicates how reasoning content may be surfaced.
type ReasoningVisibility string

const (
	ReasoningVisibilityVisible   ReasoningVisibility = "visible"
	ReasoningVisibilityHidden    ReasoningVisibility = "hidden"
	ReasoningVisibilityRedacted  ReasoningVisibility = "redacted"
	ReasoningVisibilityTokenOnly ReasoningVisibility = "token_only"
)

// MediaModality identifies one media modality.
type MediaModality string

const (
	MediaModalityImage    MediaModality = "image"
	MediaModalityAudio    MediaModality = "audio"
	MediaModalityVideo    MediaModality = "video"
	MediaModalityDocument MediaModality = "document"
	MediaModalityFile     MediaModality = "file"
)

// MediaSourceKind identifies how one media item is referenced.
type MediaSourceKind string

const (
	MediaSourceInline       MediaSourceKind = "inline"
	MediaSourceAttachment   MediaSourceKind = "attachment"
	MediaSourceURL          MediaSourceKind = "url"
	MediaSourceProviderFile MediaSourceKind = "provider_file"
	MediaSourceLocalRef     MediaSourceKind = "local_ref"
)

// ToolSpecKind identifies one tool declaration family.
type ToolSpecKind string

const (
	ToolSpecKindFunction         ToolSpecKind = "function"
	ToolSpecKindProviderExecuted ToolSpecKind = "provider_executed"
)

// OutputMode identifies one provider-neutral desired output contract.
// Providers translate supported modes into native request parameters. Runtime
// validation rejects unsupported modes instead of silently degrading to text.
type OutputMode string

const (
	OutputModeText   OutputMode = "text"
	OutputModeJSON   OutputMode = "json"
	OutputModeSchema OutputMode = "schema"
)

// ResponseStatus identifies one model response lifecycle state.
type ResponseStatus string

const (
	ResponseStatusInProgress ResponseStatus = "in_progress"
	ResponseStatusCompleted  ResponseStatus = "completed"
	ResponseStatusCancelled  ResponseStatus = "cancelled"
	ResponseStatusFailed     ResponseStatus = "failed"
)

// StreamEventType identifies one provider stream event shape.
type StreamEventType string

const (
	StreamEventPartDelta    StreamEventType = "part_delta"
	StreamEventMessageDone  StreamEventType = "message_done"
	StreamEventStepDone     StreamEventType = "step_done"
	StreamEventTurnDone     StreamEventType = "turn_done"
	StreamEventAttemptReset StreamEventType = "attempt_reset"
)

// AttemptReset carries retry attempt information for client side speculative buffer clearing.
type AttemptReset struct {
	Attempt          int   `json:"attempt"`
	Retrying         bool  `json:"retrying"`
	MaxRetries       int   `json:"max_retries,omitempty"`
	RetryDelayMillis int64 `json:"retry_delay_ms,omitempty"`
}

// ReplayMeta preserves replay metadata such as reasoning signatures.
type ReplayMeta struct {
	Provider string `json:"provider,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Token    string `json:"token,omitempty"`
}

// Replay kinds for provider-executed tool blocks carried in ReasoningPart.Replay.
// Provider adapters and compaction projection share these definitions.
const (
	ReplayKindAnthropicServerToolUse       = "server_tool_use"
	ReplayKindAnthropicWebSearchToolResult = "web_search_tool_result"
	ReplayKindGeminiServerToolCall         = "server_tool_call"
	ReplayKindGeminiServerToolResponse     = "server_tool_response"
)

// IsServerToolReplayKind reports whether kind identifies a provider-executed
// tool replay block that must be preserved when stripping stale reasoning.
func IsServerToolReplayKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case ReplayKindAnthropicServerToolUse,
		ReplayKindAnthropicWebSearchToolResult,
		ReplayKindGeminiServerToolCall,
		ReplayKindGeminiServerToolResponse:
		return true
	default:
		return false
	}
}

// MessageOrigin records provider/model metadata about one message.
type MessageOrigin struct {
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model,omitempty"`
	RawFinishReason string `json:"raw_finish_reason,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
}

type TextPart struct {
	Text      string     `json:"text"`
	Citations []Citation `json:"citations,omitempty"`
}

type ReasoningPart struct {
	VisibleText     *string                    `json:"visible_text,omitempty"`
	Visibility      ReasoningVisibility        `json:"visibility,omitempty"`
	Replay          *ReplayMeta                `json:"replay,omitempty"`
	ProviderDetails map[string]json.RawMessage `json:"provider_details,omitempty"`
}

type ToolUsePart struct {
	ID              string                     `json:"id,omitempty"`
	Name            string                     `json:"name,omitempty"`
	Input           json.RawMessage            `json:"input,omitempty"`
	Replay          *ReplayMeta                `json:"replay,omitempty"`
	ProviderDetails map[string]json.RawMessage `json:"provider_details,omitempty"`
}

type ToolResultPart struct {
	ToolUseID string `json:"tool_use_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Content   []Part `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

type MediaSource struct {
	Attachment AttachmentRef   `json:"attachment,omitzero"`
	Kind       MediaSourceKind `json:"kind,omitempty"`
	Data       string          `json:"data,omitempty"`
	URI        string          `json:"uri,omitempty"`
	FileID     string          `json:"file_id,omitempty"`
	LocalRef   string          `json:"local_ref,omitempty"`
}

type MediaPart struct {
	Modality MediaModality `json:"modality,omitempty"`
	Source   MediaSource   `json:"source"`
	MimeType string        `json:"mime_type,omitempty"`
	Name     string        `json:"name,omitempty"`
}

type JSONPart struct {
	Value json.RawMessage `json:"value,omitempty"`
}

type FileRefPart struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	URI      string `json:"uri,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	LocalRef string `json:"local_ref,omitempty"`
}

// Part is the provider-neutral semantic message unit.
type Part struct {
	Kind       PartKind        `json:"kind"`
	Text       *TextPart       `json:"text,omitempty"`
	Reasoning  *ReasoningPart  `json:"reasoning,omitempty"`
	ToolUse    *ToolUsePart    `json:"tool_use,omitempty"`
	ToolResult *ToolResultPart `json:"tool_result,omitempty"`
	Media      *MediaPart      `json:"media,omitempty"`
	JSON       *JSONPart       `json:"json,omitempty"`
	FileRef    *FileRefPart    `json:"file_ref,omitempty"`
}

func NewTextPart(text string) Part {
	return Part{Kind: PartKindText, Text: &TextPart{Text: text}}
}

func NewReasoningPart(text string, visibility ReasoningVisibility) Part {
	visible := text
	part := &ReasoningPart{Visibility: visibility}
	if part.Visibility == "" {
		part.Visibility = ReasoningVisibilityVisible
	}
	if text != "" {
		part.VisibleText = &visible
	}
	return Part{Kind: PartKindReasoning, Reasoning: part}
}

func NewToolUsePart(id, name string, input json.RawMessage) Part {
	return Part{
		Kind: PartKindToolUse,
		ToolUse: &ToolUsePart{
			ID:    id,
			Name:  name,
			Input: NormalizeToolUseInput(input),
		},
	}
}

const (
	rawToolUseInputKey        = "__caelis_raw_tool_input"
	rawToolUseInputWrappedKey = "__caelis_raw_tool_input_wrapped"
)

// NormalizeToolUseInput returns model-canonical JSON for tool-use input.
// Invalid provider fragments are preserved inside a valid wrapper object so
// durable replay never stores malformed RawMessage bytes.
func NormalizeToolUseInput(input json.RawMessage) json.RawMessage {
	raw := strings.TrimSpace(string(input))
	if raw == "" {
		return nil
	}
	if json.Valid([]byte(raw)) {
		return append(json.RawMessage(nil), raw...)
	}
	wrapped, err := json.Marshal(map[string]any{
		rawToolUseInputWrappedKey: true,
		rawToolUseInputKey:        raw,
	})
	if err != nil {
		return nil
	}
	return json.RawMessage(wrapped)
}

func NewToolResultJSONPart(toolUseID, name string, value map[string]any, isError bool) Part {
	raw, _ := json.Marshal(value)
	return Part{
		Kind: PartKindToolResult,
		ToolResult: &ToolResultPart{
			ToolUseID: toolUseID,
			Name:      name,
			Content:   []Part{{Kind: PartKindJSON, JSON: &JSONPart{Value: raw}}},
			IsError:   isError,
		},
	}
}

func NewMediaPart(modality MediaModality, source MediaSource, mimeType, name string) Part {
	return Part{
		Kind: PartKindMedia,
		Media: &MediaPart{
			Modality: modality,
			Source:   source,
			MimeType: mimeType,
			Name:     name,
		},
	}
}

func NewJSONPart(raw json.RawMessage) Part {
	return Part{Kind: PartKindJSON, JSON: &JSONPart{Value: append(json.RawMessage(nil), raw...)}}
}

func NewMessage(role Role, parts ...Part) Message {
	return Message{Role: role, Parts: CloneParts(parts)}
}

func NewTextMessage(role Role, text string) Message {
	if text == "" {
		return Message{Role: role}
	}
	return NewMessage(role, NewTextPart(text))
}

func NewReasoningMessage(role Role, text string, visibility ReasoningVisibility) Message {
	if text == "" {
		return Message{Role: role}
	}
	return NewMessage(role, NewReasoningPart(text, visibility))
}

func PartFromContentPart(part ContentPart) Part {
	switch part.Type {
	case ContentPartImage:
		return NewMediaPart(MediaModalityImage, MediaSource{
			Kind: MediaSourceInline,
			Data: part.Data,
		}, part.MimeType, part.FileName)
	default:
		return NewTextPart(part.Text)
	}
}

func PartsFromContentParts(parts []ContentPart) []Part {
	if len(parts) == 0 {
		return nil
	}
	out := make([]Part, 0, len(parts))
	for _, part := range parts {
		out = append(out, PartFromContentPart(part))
	}
	return out
}

func ContentPartFromPart(part Part) (ContentPart, bool) {
	switch part.Kind {
	case PartKindText:
		if part.Text == nil {
			return ContentPart{}, false
		}
		return ContentPart{Type: ContentPartText, Text: part.Text.Text}, true
	case PartKindMedia:
		if part.Media == nil || part.Media.Modality != MediaModalityImage {
			return ContentPart{}, false
		}
		if part.Media.Source.Kind != MediaSourceInline {
			return ContentPart{}, false
		}
		return ContentPart{
			Type:     ContentPartImage,
			MimeType: part.Media.MimeType,
			Data:     part.Media.Source.Data,
			FileName: part.Media.Name,
		}, true
	default:
		return ContentPart{}, false
	}
}

func ContentPartsFromParts(parts []Part) []ContentPart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]ContentPart, 0, len(parts))
	for _, part := range parts {
		cp, ok := ContentPartFromPart(part)
		if ok {
			out = append(out, cp)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MessageFromContentParts converts prompt content parts into one message.
func MessageFromContentParts(role Role, parts []ContentPart) Message {
	return Message{Role: role, Parts: PartsFromContentParts(parts)}
}

// MessageFromTextAndContentParts merges one plain-text prompt with one content
// part slice into one provider-neutral message.
func MessageFromTextAndContentParts(role Role, text string, parts []ContentPart) Message {
	prepared := append([]ContentPart(nil), parts...)
	if strings.TrimSpace(text) != "" && len(prepared) == 0 {
		return NewTextMessage(role, text)
	}
	if strings.TrimSpace(text) != "" {
		hasText := false
		for _, part := range prepared {
			if part.Type == ContentPartText && strings.TrimSpace(part.Text) != "" {
				hasText = true
				break
			}
		}
		if !hasText {
			prepared = append([]ContentPart{{Type: ContentPartText, Text: text}}, prepared...)
		}
	}
	return MessageFromContentParts(role, prepared)
}

func MessageFromToolCalls(role Role, calls []ToolCall, text string) Message {
	parts := make([]Part, 0, len(calls)+1)
	if strings.TrimSpace(text) != "" {
		parts = append(parts, NewTextPart(text))
	}
	for _, call := range calls {
		part := NewToolUsePart(call.ID, call.Name, json.RawMessage(strings.TrimSpace(call.Args)))
		if part.ToolUse != nil && strings.TrimSpace(call.ThoughtSignature) != "" {
			part.ToolUse.Replay = &ReplayMeta{Token: call.ThoughtSignature}
		}
		parts = append(parts, part)
	}
	return Message{Role: role, Parts: parts}
}

func MessageFromAssistantParts(text string, reasoning string, calls []ToolCall) Message {
	parts := make([]Part, 0, len(calls)+2)
	if strings.TrimSpace(reasoning) != "" {
		parts = append(parts, NewReasoningPart(reasoning, ReasoningVisibilityVisible))
	}
	if strings.TrimSpace(text) != "" {
		parts = append(parts, NewTextPart(text))
	}
	for _, call := range calls {
		part := NewToolUsePart(call.ID, call.Name, json.RawMessage(strings.TrimSpace(call.Args)))
		if part.ToolUse != nil && strings.TrimSpace(call.ThoughtSignature) != "" {
			part.ToolUse.Replay = &ReplayMeta{Token: call.ThoughtSignature}
		}
		parts = append(parts, part)
	}
	return Message{Role: RoleAssistant, Parts: parts}
}

type FunctionToolSpec struct {
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      bool           `json:"strict,omitempty"`
}

type ProviderExecutedToolSpec struct {
	Name            string                     `json:"name,omitempty"`
	Provider        string                     `json:"provider,omitempty"`
	ProviderDetails map[string]json.RawMessage `json:"provider_details,omitempty"`
}

// ToolSpec is the provider-neutral visible tool declaration.
type ToolSpec struct {
	Kind             ToolSpecKind              `json:"kind"`
	Function         *FunctionToolSpec         `json:"function,omitempty"`
	ProviderExecuted *ProviderExecutedToolSpec `json:"provider_executed,omitempty"`
}

func NewFunctionToolSpec(name, description string, parameters map[string]any) ToolSpec {
	return ToolSpec{
		Kind: ToolSpecKindFunction,
		Function: &FunctionToolSpec{
			Name:        name,
			Description: description,
			Parameters:  cloneAnyMap(parameters),
		},
	}
}

func NewProviderExecutedToolSpec(provider, name string, details map[string]json.RawMessage) ToolSpec {
	return ToolSpec{
		Kind: ToolSpecKindProviderExecuted,
		ProviderExecuted: &ProviderExecutedToolSpec{
			Name:            strings.TrimSpace(name),
			Provider:        strings.TrimSpace(provider),
			ProviderDetails: cloneRawMessageMap(details),
		},
	}
}

// FunctionToolDefinitions returns detached function declarations in request order.
func FunctionToolDefinitions(specs []ToolSpec) []FunctionToolSpec {
	if len(specs) == 0 {
		return nil
	}
	out := make([]FunctionToolSpec, 0, len(specs))
	for _, spec := range specs {
		if spec.Kind != ToolSpecKindFunction || spec.Function == nil {
			continue
		}
		out = append(out, FunctionToolSpec{
			Name:        spec.Function.Name,
			Description: spec.Function.Description,
			Parameters:  cloneAnyMap(spec.Function.Parameters),
			Strict:      spec.Function.Strict,
		})
	}
	return out
}

// OutputSpec defines the desired provider-neutral output contract for one
// request. Callers should use the same spec across providers and parse the
// returned content; provider implementations decide how much of the contract can
// be enforced natively.
type OutputSpec struct {
	Mode            OutputMode     `json:"mode,omitempty"`
	JSONSchema      map[string]any `json:"json_schema,omitempty"`
	MaxOutputTokens int            `json:"max_output_tokens,omitempty"`
}

// Message is one semantic message in model context.
type Message struct {
	Role   Role           `json:"role"`
	Parts  []Part         `json:"parts,omitempty"`
	Origin *MessageOrigin `json:"origin,omitempty"`
}

func (m Message) TextContent() string {
	texts := make([]string, 0, len(m.Parts))
	for _, part := range m.Parts {
		if part.Text != nil && part.Text.Text != "" {
			texts = append(texts, part.Text.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (m Message) ReasoningParts() []ReasoningPart {
	out := make([]ReasoningPart, 0, len(m.Parts))
	for _, part := range m.Parts {
		if part.Reasoning != nil {
			out = append(out, *cloneReasoningPart(part.Reasoning))
		}
	}
	return out
}

func (m Message) ToolUses() []ToolUsePart {
	out := make([]ToolUsePart, 0, len(m.Parts))
	for _, part := range m.Parts {
		if part.ToolUse != nil {
			out = append(out, *cloneToolUsePart(part.ToolUse))
		}
	}
	return out
}

// ToolCallCount counts calls without copying or decoding their inputs.
func (m Message) ToolCallCount() int {
	count := 0
	for i := range m.Parts {
		if m.Parts[i].ToolUse != nil {
			count++
		}
	}
	return count
}

// ToolCalls projects protocol calls in part order. The returned strings are
// independent of the message's mutable input and provider buffers.
func (m Message) ToolCalls() []ToolCall {
	out := make([]ToolCall, 0, m.ToolCallCount())
	for i := range m.Parts {
		use := m.Parts[i].ToolUse
		if use == nil {
			continue
		}
		out = append(out, ToolCall{
			ID:               use.ID,
			Name:             use.Name,
			Args:             toolUseInputArgs(use.Input),
			ThoughtSignature: replayToken(use.Replay),
		})
	}
	return out
}

func toolUseInputArgs(input json.RawMessage) string {
	raw := strings.TrimSpace(string(input))
	// Ordinary inputs are already JSON. Only a reserved wrapper (possibly
	// with Unicode-escaped keys) needs to be decoded here.
	if !strings.Contains(raw, rawToolUseInputWrappedKey) && !strings.Contains(raw, `\u`) {
		return raw
	}
	var wrapped map[string]any
	if err := json.Unmarshal(input, &wrapped); err == nil && len(wrapped) == 2 {
		if wrapped[rawToolUseInputWrappedKey] == true {
			if value, ok := wrapped[rawToolUseInputKey].(string); ok {
				return strings.TrimSpace(value)
			}
		}
	}
	return raw
}

// ToolResultCount counts result parts without copying their content.
func (m Message) ToolResultCount() int {
	count := 0
	for i := range m.Parts {
		if m.Parts[i].ToolResult != nil {
			count++
		}
	}
	return count
}

func (m Message) ToolResults() []ToolResultPart {
	out := make([]ToolResultPart, 0, m.ToolResultCount())
	for _, part := range m.Parts {
		if part.ToolResult != nil {
			out = append(out, *cloneToolResultPart(part.ToolResult))
		}
	}
	return out
}

func (m Message) ToolResponse() *ToolResponse {
	for i := range m.Parts {
		first := m.Parts[i].ToolResult
		if first == nil {
			continue
		}
		result := toolResponseResultFromParts(first.Content)
		if result == nil {
			result = map[string]any{}
		}
		return &ToolResponse{ID: first.ToolUseID, Name: first.Name, Result: result}
	}
	return nil
}

func toolResponseResultFromParts(parts []Part) map[string]any {
	for _, part := range parts {
		if raw := part.JSONValue(); len(raw) > 0 {
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return map[string]any{"result": strings.TrimSpace(string(raw))}
			}
			if payload, ok := decoded.(map[string]any); ok {
				return payload
			}
			return map[string]any{"result": decoded}
		}
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Text != nil && part.Text.Text != "" {
			texts = append(texts, part.Text.Text)
		}
	}
	if len(texts) == 0 {
		return nil
	}
	return map[string]any{"result": strings.Join(texts, "\n")}
}

func (m Message) ReasoningText() string {
	parts := m.ReasoningParts()
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.VisibleText != nil && *part.VisibleText != "" {
			texts = append(texts, *part.VisibleText)
		}
	}
	return strings.Join(texts, "\n")
}

// ReasoningConfig controls provider reasoning/thinking behavior.
type ReasoningConfig struct {
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Effort       string `json:"effort,omitempty"`
}

// ServiceTier selects an optional provider request service level.
type ServiceTier string

const (
	// ServiceTierPriority requests priority processing when the provider supports it.
	ServiceTierPriority ServiceTier = "priority"
)

// Request is the provider-agnostic model request contract.
type Request struct {
	// Source binds the assembled messages to observed Session history. It is
	// local bookkeeping and must not be sent to providers.
	Source *RequestSource `json:"-"`
	// DisableTools closes tool selection for this step while retaining definitions
	// needed to interpret prior tool calls. Providers use their native no-tool
	// choice; protocols without one omit declarations from the wire request.
	DisableTools bool `json:"disable_tools,omitempty"`
	// BaseInstructionCount marks the leading Instructions supplied by stable
	// configuration and frozen Session guidance. Providers may place that prefix
	// before ordered history. The remaining parts apply only to this request.
	BaseInstructionCount int             `json:"base_instruction_count,omitempty"`
	Instructions         []Part          `json:"instructions,omitempty"`
	Messages             []Message       `json:"messages,omitempty"`
	Tools                []ToolSpec      `json:"tools,omitempty"`
	Output               *OutputSpec     `json:"output,omitempty"`
	Reasoning            ReasoningConfig `json:"reasoning,omitempty"`
	ServiceTier          ServiceTier     `json:"service_tier,omitempty"`
	Stream               bool            `json:"stream,omitempty"`
}

// Usage reports model token usage on a best-effort basis.
type Usage struct {
	CacheReadAccounting CacheReadAccounting `json:"cache_read_accounting,omitempty"`
	// Cache writes are an input breakdown already included in PromptTokens.
	CacheWriteTokens           int  `json:"cache_write_tokens,omitempty"`
	CacheWrite5mTokens         int  `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens         int  `json:"cache_write_1h_tokens,omitempty"`
	CachedInputTokensReported  bool `json:"cached_input_tokens_reported,omitempty"`
	CacheWriteTokensReported   bool `json:"cache_write_tokens_reported,omitempty"`
	CacheWrite5mTokensReported bool `json:"cache_write_5m_tokens_reported,omitempty"`
	CacheWrite1hTokensReported bool `json:"cache_write_1h_tokens_reported,omitempty"`

	// Reported marks explicitly supplied zero usage. Nonzero counters also
	// imply availability; callers should use IsReported.
	Reported          bool `json:"reported,omitempty"`
	PromptTokens      int  `json:"prompt_tokens,omitempty"`
	CachedInputTokens int  `json:"cached_input_tokens,omitempty"`
	CompletionTokens  int  `json:"completion_tokens,omitempty"`
	ReasoningTokens   int  `json:"reasoning_tokens,omitempty"`
	TotalTokens       int  `json:"total_tokens,omitempty"`
	// CostMicros is provider-reported monetary usage in one millionth of the
	// configured billing currency unit. Zero means unavailable or no charge.
	CostMicros int64 `json:"cost_micros,omitempty"`
}

// FinishReason describes why a model turn ended.
type FinishReason string

const (
	FinishReasonUnknown       FinishReason = ""
	FinishReasonStop          FinishReason = "stop"
	FinishReasonLength        FinishReason = "length"
	FinishReasonToolCalls     FinishReason = "tool_calls"
	FinishReasonContentFilter FinishReason = "content_filter"
	FinishReasonRefusal       FinishReason = "refusal"
)

// PartDelta is one incremental provider-neutral part update.
type PartDelta struct {
	Index     int      `json:"index,omitempty"`
	Kind      PartKind `json:"kind,omitempty"`
	TextDelta string   `json:"text_delta,omitempty"`
}

// Response is the completed semantic result of one step or turn.
type Response struct {
	// InvocationID is assigned by Generate, never trusted from provider payloads.
	InvocationID        string         `json:"-"`
	Message             Message        `json:"message"`
	StepComplete        bool           `json:"step_complete,omitempty"`
	TurnComplete        bool           `json:"turn_complete,omitempty"`
	Status              ResponseStatus `json:"status,omitempty"`
	FinishReason        FinishReason   `json:"finish_reason,omitempty"`
	RawFinishReason     string         `json:"raw_finish_reason,omitempty"`
	Usage               Usage          `json:"usage,omitempty"`
	Model               string         `json:"model,omitempty"`
	Provider            string         `json:"provider,omitempty"`
	ContextWindowTokens int            `json:"context_window_tokens,omitempty"`
	// FinishReasonReported distinguishes an adapter-normalized terminal reason
	// (including Unknown) from providers that do not report termination metadata.
	FinishReasonReported bool `json:"finish_reason_reported,omitempty"`
}

// StreamEvent is the unified event contract consumed by upper layers.
type StreamEvent struct {
	Type      StreamEventType `json:"type"`
	PartDelta *PartDelta      `json:"part_delta,omitempty"`
	*Response
	AttemptReset *AttemptReset `json:"attempt_reset,omitempty"`
}

func StreamEventFromResponse(resp *Response) *StreamEvent {
	if resp == nil {
		return nil
	}
	cp := *resp
	cp.Message = CloneMessage(resp.Message)
	eventType := StreamEventMessageDone
	switch {
	case cp.TurnComplete:
		eventType = StreamEventTurnDone
	case cp.StepComplete:
		eventType = StreamEventStepDone
	}
	return &StreamEvent{
		Type:     eventType,
		Response: &cp,
	}
}

// LLM is the provider-neutral model boundary used by the future runtime.
type LLM interface {
	Name() string
	Generate(context.Context, *Request) iter.Seq2[*StreamEvent, error]
}

// ErrUnsupportedReasoningEffort identifies a pre-generation rejection of the
// reasoning effort parameter or value. Generic request errors do not qualify.
var ErrUnsupportedReasoningEffort = errors.New("model: unsupported reasoning effort")

// ContextOverflowError indicates the request exceeds the model context window.
type ContextOverflowError struct {
	Cause error
}

func (e *ContextOverflowError) Error() string {
	if e.Cause != nil {
		return "model: context overflow: " + e.Cause.Error()
	}
	return "model: context overflow"
}

func (e *ContextOverflowError) Unwrap() error { return e.Cause }

func (e *ContextOverflowError) ErrorCode() errorcode.Code { return errorcode.ResourceExhausted }

func IsContextOverflow(err error) bool {
	var coe *ContextOverflowError
	return errors.As(err, &coe)
}

func CloneMessage(msg Message) Message {
	cp := msg
	cp.Parts = CloneParts(msg.Parts)
	if msg.Origin != nil {
		origin := *msg.Origin
		cp.Origin = &origin
	}
	return cp
}

func CloneMessages(messages []Message) []Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		out = append(out, CloneMessage(msg))
	}
	return out
}

func CloneParts(parts []Part) []Part {
	if len(parts) == 0 {
		return nil
	}
	out := make([]Part, 0, len(parts))
	for _, part := range parts {
		cp := part
		if part.Text != nil {
			text := *part.Text
			text.Citations = cloneCitations(part.Text.Citations)
			cp.Text = &text
		}
		cp.Reasoning = cloneReasoningPart(part.Reasoning)
		cp.ToolUse = cloneToolUsePart(part.ToolUse)
		cp.ToolResult = cloneToolResultPart(part.ToolResult)
		if part.Media != nil {
			media := *part.Media
			cp.Media = &media
		}
		if part.JSON != nil {
			cp.JSON = &JSONPart{Value: append(json.RawMessage(nil), part.JSON.Value...)}
		}
		if part.FileRef != nil {
			fileRef := *part.FileRef
			cp.FileRef = &fileRef
		}
		out = append(out, cp)
	}
	return out
}

func cloneCitations(citations []Citation) []Citation {
	if len(citations) == 0 {
		return nil
	}
	out := make([]Citation, len(citations))
	for i, citation := range citations {
		out[i] = citation
		out[i].Sources = append([]CitationSource(nil), citation.Sources...)
	}
	return out
}

func (p Part) JSONValue() json.RawMessage {
	if p.JSON == nil {
		return nil
	}
	return append(json.RawMessage(nil), p.JSON.Value...)
}

func cloneReasoningPart(part *ReasoningPart) *ReasoningPart {
	if part == nil {
		return nil
	}
	cp := *part
	if part.VisibleText != nil {
		text := *part.VisibleText
		cp.VisibleText = &text
	}
	if part.Replay != nil {
		replay := *part.Replay
		cp.Replay = &replay
	}
	if len(part.ProviderDetails) > 0 {
		cp.ProviderDetails = make(map[string]json.RawMessage, len(part.ProviderDetails))
		for key, value := range part.ProviderDetails {
			cp.ProviderDetails[key] = append(json.RawMessage(nil), value...)
		}
	}
	return &cp
}

func cloneToolUsePart(part *ToolUsePart) *ToolUsePart {
	if part == nil {
		return nil
	}
	cp := *part
	cp.Input = append(json.RawMessage(nil), part.Input...)
	if part.Replay != nil {
		replay := *part.Replay
		cp.Replay = &replay
	}
	if len(part.ProviderDetails) > 0 {
		cp.ProviderDetails = make(map[string]json.RawMessage, len(part.ProviderDetails))
		for key, value := range part.ProviderDetails {
			cp.ProviderDetails[key] = append(json.RawMessage(nil), value...)
		}
	}
	return &cp
}

func cloneToolResultPart(part *ToolResultPart) *ToolResultPart {
	if part == nil {
		return nil
	}
	cp := *part
	cp.Content = CloneParts(part.Content)
	return &cp
}

func replayToken(meta *ReplayMeta) string {
	if meta == nil {
		return ""
	}
	return strings.TrimSpace(meta.Token)
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
