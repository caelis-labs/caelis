package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

const (
	chatGPTReplayProvider = "chatgpt"
	chatGPTReplayKind     = "reasoning_encrypted_content"
	// Only opt-in schemas accepted by the shared strict converter qualify.
	chatGPTStrictFunctionTools = true
)

type chatGPTRequest struct {
	Model        string            `json:"model"`
	Input        []any             `json:"input"`
	Instructions string            `json:"instructions,omitempty"`
	Tools        []chatGPTTool     `json:"tools,omitempty"`
	ToolChoice   string            `json:"tool_choice,omitempty"`
	PromptCache  string            `json:"prompt_cache_key,omitempty"`
	MaxOutputTok int               `json:"max_output_tokens,omitempty"`
	Store        bool              `json:"store"`
	Include      []string          `json:"include,omitempty"`
	Reasoning    *chatGPTReasoning `json:"reasoning,omitempty"`
	ServiceTier  model.ServiceTier `json:"service_tier,omitempty"`
	Stream       bool              `json:"stream"`
}

type chatGPTReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type chatGPTInputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatGPTInputImage struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

type chatGPTMessageInput struct {
	Type    string `json:"type,omitempty"`
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type chatGPTOutputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatGPTAssistantInput struct {
	Role    string              `json:"role"`
	Content []chatGPTOutputText `json:"content"`
}

type chatGPTReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatGPTReasoningInput struct {
	Type             string                    `json:"type"`
	Summary          []chatGPTReasoningSummary `json:"summary"`
	EncryptedContent string                    `json:"encrypted_content"`
}

type chatGPTFunctionCallInput struct {
	Namespace string `json:"namespace,omitempty"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatGPTFunctionOutputInput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"`
}

type chatGPTTool struct {
	Tools       []chatGPTTool  `json:"tools,omitempty"`
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      bool           `json:"-"`
}

// Only function declarations accept strict. Preserve explicit false on the wire.
func (tool chatGPTTool) MarshalJSON() ([]byte, error) {
	type fields chatGPTTool
	if tool.Type != "function" {
		return json.Marshal(fields(tool))
	}
	return json.Marshal(struct {
		fields
		Strict bool `json:"strict"`
	}{fields(tool), tool.Strict})
}

func (l *chatGPTLLM) buildRequest(ctx context.Context, req *model.Request) (chatGPTRequest, error) {
	if req == nil {
		return chatGPTRequest{}, fmt.Errorf("model: request is nil")
	}
	if req.Reasoning.BudgetTokens > 0 {
		return chatGPTRequest{}, errorcode.New(errorcode.Unsupported, "chatgpt: reasoning token budgets are unsupported")
	}
	if req.Output != nil && req.Output.Mode != "" && req.Output.Mode != model.OutputModeText {
		return chatGPTRequest{}, &model.OutputSpecError{
			Mode:   req.Output.Mode,
			Detail: "ChatGPT Responses structured output is not implemented",
		}
	}
	placement := responsesTopLevelInstructions
	if l.baseURL == defaultChatGPTBaseURL {
		placement = responsesOrderedInstructions
	}
	// ChatGPT subscription sharing rejects inline audio input on /v1/responses.
	instructions, input, err := openAIResponsesRequestInputs(ctx, req, chatGPTReplayProvider, placement, false)
	if err != nil {
		return chatGPTRequest{}, err
	}
	for i, item := range input {
		if call, ok := item.(chatGPTFunctionCallInput); ok {
			call.Namespace = "caelis"
			input[i] = call
		}
	}
	tools := chatGPTTools(req.Tools, chatGPTStrictFunctionTools)
	toolChoice := ""
	if len(tools) > 0 {
		tools = []chatGPTTool{{Type: "namespace", Name: "caelis", Description: "Caelis local and MCP tools", Tools: tools}}
		toolChoice = "auto"
	}
	if req.DisableTools {
		toolChoice = "none"
	}
	reasoning := &chatGPTReasoning{Effort: chatGPTReasoningEffort(req.Reasoning.Effort), Summary: "auto"}
	include := []string{"reasoning.encrypted_content"}
	if l.reasoningMode == "none" {
		reasoning = nil
		include = nil
	}
	return chatGPTRequest{
		Model:        l.name,
		Input:        input,
		Instructions: instructions,
		Tools:        tools,
		ToolChoice:   toolChoice,
		Store:        false,
		Include:      include,
		Reasoning:    reasoning,
		ServiceTier:  req.ServiceTier,
		Stream:       true,
	}, nil
}

func chatGPTReasoningEffort(effort string) string {
	effort = strings.TrimSpace(effort)
	if effort == "persistent" {
		return "disabled"
	}
	return effort
}

func chatGPTTools(specs []model.ToolSpec, strictFunctionTools bool) []chatGPTTool {
	tools := fromKernelTools(model.FunctionToolDefinitions(specs), strictFunctionTools)
	if len(tools) == 0 {
		return nil
	}
	out := make([]chatGPTTool, 0, len(tools))
	for _, tool := range tools {
		definition := tool.Function
		out = append(out, chatGPTTool{
			Type:        "function",
			Name:        strings.TrimSpace(definition.Name),
			Description: definition.Description,
			Parameters:  cloneAnyMap(definition.Parameters),
			Strict:      definition.Strict,
		})
	}
	return out
}

type responsesInstructionPlacement uint8

const (
	responsesTopLevelInstructions responsesInstructionPlacement = iota
	responsesOrderedInstructions
)

func openAIResponsesRequestInputs(ctx context.Context, req *model.Request, replayProvider string, placement responsesInstructionPlacement, audio bool) (string, []any, error) {
	parts := req.Instructions
	var prefix string
	if count := req.BaseInstructionCount; placement != responsesTopLevelInstructions && count > 0 && count <= len(parts) {
		var err error
		prefix, err = chatGPTTextOnly(parts[:count], "base instructions")
		if err != nil {
			return "", nil, err
		}
		parts = parts[count:]
	}
	instructions, input, err := encodeResponsesInputs(parts, req.Messages, replayProvider, placement, sdkctx.RequestMessageTail(ctx), audio)
	if err != nil {
		return "", nil, err
	}
	if prefix != "" {
		input = append([]any{responsesDeveloperMessage(prefix)}, input...)
	}
	if placement == responsesOrderedInstructions && instructions != "" {
		input = append(input, responsesDeveloperMessage(instructions))
		instructions = ""
	}
	return instructions, input, nil
}

func responsesDeveloperMessage(text string) chatGPTMessageInput {
	return chatGPTMessageInput{
		Type: "message", Role: "developer",
		Content: []any{chatGPTInputText{Type: "input_text", Text: text}},
	}
}

func openAIResponsesInputs(instructionParts []model.Part, messages []model.Message, replayProvider string) (string, []any, error) {
	return encodeResponsesInputs(instructionParts, messages, replayProvider, responsesTopLevelInstructions, 0, false)
}

func encodeResponsesInputs(instructionParts []model.Part, messages []model.Message, replayProvider string, placement responsesInstructionPlacement, tail int, audio bool) (string, []any, error) {
	out := make([]any, 0, len(messages))
	instructions := make([]string, 0, 1)
	seenToolCalls := map[string]struct{}{}
	if len(instructionParts) > 0 {
		text, err := chatGPTTextOnly(instructionParts, "instructions")
		if err != nil {
			return "", nil, err
		}
		if text != "" {
			instructions = append(instructions, text)
		}
	}
	for i, message := range messages {
		if placement == responsesOrderedInstructions && i == len(messages)-tail && len(instructions) > 0 {
			out = append(out, responsesDeveloperMessage(strings.Join(instructions, "\n\n")))
			instructions = nil
		}
		switch message.Role {
		case model.RoleSystem:
			text, err := chatGPTTextOnly(message.Parts, "system message")
			if err != nil {
				return "", nil, err
			}
			if text == "" {
				continue
			}
			if placement == responsesOrderedInstructions {
				out = append(out, responsesDeveloperMessage(text))
			} else {
				instructions = append(instructions, text)
			}
		case model.RoleUser:
			content, err := chatGPTUserContent(message.Parts, audio)
			if err != nil {
				return "", nil, err
			}
			if len(content) == 0 {
				return "", nil, errorcode.New(errorcode.InvalidArgument, "chatgpt: user message has no supported content")
			}
			out = append(out, chatGPTMessageInput{Role: string(model.RoleUser), Content: content})
		case model.RoleAssistant:
			var err error
			out, err = openAIResponsesAssistantContent(out, message.Parts, seenToolCalls, replayProvider)
			if err != nil {
				return "", nil, err
			}
		case model.RoleTool:
			for _, result := range message.ToolResults() {
				callID := strings.TrimSpace(result.ToolUseID)
				if callID == "" {
					continue
				}
				if _, ok := seenToolCalls[callID]; !ok {
					continue
				}
				output, err := chatGPTToolResultOutput(result, audio)
				if err != nil {
					return "", nil, err
				}
				out = append(out, chatGPTFunctionOutputInput{Type: "function_call_output", CallID: callID, Output: output})
			}
		default:
			return "", nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("chatgpt: unsupported message role %q", message.Role))
		}
	}
	return strings.Join(instructions, "\n\n"), out, nil
}

func chatGPTTextOnly(parts []model.Part, contextLabel string) (string, error) {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Kind != model.PartKindText || part.Text == nil {
			return "", errorcode.New(errorcode.Unsupported, fmt.Sprintf("chatgpt: %s contains unsupported part %q", contextLabel, part.Kind))
		}
		if part.Text.Text != "" {
			texts = append(texts, part.Text.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

func chatGPTUserContent(parts []model.Part, audio bool) ([]any, error) {
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case model.PartKindText:
			if part.Text != nil {
				out = append(out, chatGPTInputText{Type: "input_text", Text: part.Text.Text})
			}
		case model.PartKindMedia:
			media, err := responsesMedia(part, audio)
			if err != nil {
				return nil, err
			}
			out = append(out, media)
		default:
			return nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("chatgpt: user message contains unsupported part %q", part.Kind))
		}
	}
	return out, nil
}

func responsesMedia(part model.Part, audio bool) (any, error) {
	m := part.Media
	if m == nil || m.Modality != model.MediaModalityAudio {
		return chatGPTImage(part)
	}
	if !audio || m.Source.Kind != model.MediaSourceInline {
		return nil, errorcode.New(errorcode.Unsupported, "responses: inline audio requires an audio-capable model")
	}
	switch m.MimeType {
	case "audio/wav", "audio/mpeg", "audio/mp4", "audio/webm", "audio/ogg":
	default:
		return nil, errorcode.New(errorcode.InvalidArgument, "responses: unsupported audio MIME type")
	}
	prefix := "data:" + m.MimeType + ";base64,"
	data := m.Source.Data
	if len(prefix)+len(data) > 50<<20 || data == "" || strings.ContainsAny(data, "\r\n") {
		return nil, errorcode.New(errorcode.InvalidArgument, "responses: expected a nonempty audio data URL up to 50 MiB")
	}
	if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data))); err != nil {
		return nil, errorcode.New(errorcode.InvalidArgument, "responses: invalid base64 audio")
	}
	return map[string]string{"type": "input_audio", "audio_url": prefix + data}, nil
}

func chatGPTImage(part model.Part) (chatGPTInputImage, error) {
	if part.Media == nil || part.Media.Modality != model.MediaModalityImage {
		return chatGPTInputImage{}, errorcode.New(errorcode.Unsupported, "chatgpt: only image media is supported")
	}
	if part.Media.Source.Kind != model.MediaSourceInline {
		return chatGPTInputImage{}, errorcode.New(errorcode.Unsupported, "chatgpt: only inline image media is supported")
	}
	mimeType := strings.TrimSpace(part.Media.MimeType)
	data := strings.TrimSpace(part.Media.Source.Data)
	if !strings.HasPrefix(strings.ToLower(mimeType), "image/") || data == "" {
		return chatGPTInputImage{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: inline image requires an image MIME type and base64 data")
	}
	return chatGPTInputImage{Type: "input_image", ImageURL: "data:" + mimeType + ";base64," + data}, nil
}

func openAIResponsesAssistantContent(out []any, parts []model.Part, seenToolCalls map[string]struct{}, replayProvider string) ([]any, error) {
	text := make([]chatGPTOutputText, 0, 1)
	flushText := func() {
		if len(text) == 0 {
			return
		}
		out = append(out, chatGPTAssistantInput{Role: string(model.RoleAssistant), Content: text})
		text = nil
	}
	for _, part := range parts {
		switch part.Kind {
		case model.PartKindText:
			if part.Text != nil {
				text = append(text, chatGPTOutputText{Type: "output_text", Text: part.Text.Text})
			}
		case model.PartKindReasoning:
			flushText()
			if replay, ok := openAIResponsesPlainReasoningReplay(part, replayProvider); ok {
				out = append(out, replay)
			} else if replay, ok := openAIResponsesReasoningReplay(part, replayProvider); ok {
				out = append(out, replay)
			}
		case model.PartKindToolUse:
			flushText()
			call, err := chatGPTFunctionCall(part)
			if err != nil {
				return nil, err
			}
			seenToolCalls[call.CallID] = struct{}{}
			out = append(out, call)
		default:
			return nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("chatgpt: assistant message contains unsupported part %q", part.Kind))
		}
	}
	flushText()
	return out, nil
}

func openAIResponsesReasoningReplay(part model.Part, replayProvider string) (chatGPTReasoningInput, bool) {
	if part.Reasoning == nil || part.Reasoning.Replay == nil {
		return chatGPTReasoningInput{}, false
	}
	replay := part.Reasoning.Replay
	provider := strings.ToLower(strings.TrimSpace(replay.Provider))
	if provider != "" && !strings.EqualFold(provider, strings.TrimSpace(replayProvider)) {
		return chatGPTReasoningInput{}, false
	}
	kind := strings.TrimSpace(replay.Kind)
	if kind != "" && kind != chatGPTReplayKind {
		return chatGPTReasoningInput{}, false
	}
	token := strings.TrimSpace(replay.Token)
	if token == "" {
		return chatGPTReasoningInput{}, false
	}
	summary := []chatGPTReasoningSummary{}
	if part.Reasoning.VisibleText != nil && *part.Reasoning.VisibleText != "" {
		summary = append(summary, chatGPTReasoningSummary{Type: "summary_text", Text: *part.Reasoning.VisibleText})
	}
	return chatGPTReasoningInput{Type: "reasoning", Summary: summary, EncryptedContent: token}, true
}

func chatGPTFunctionCall(part model.Part) (chatGPTFunctionCallInput, error) {
	if part.ToolUse == nil {
		return chatGPTFunctionCallInput{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: tool-use part is empty")
	}
	callID := strings.TrimSpace(part.ToolUse.ID)
	name := strings.TrimSpace(part.ToolUse.Name)
	if callID == "" || name == "" {
		return chatGPTFunctionCallInput{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: tool call requires id and name")
	}
	arguments := "{}"
	if calls := model.NewMessage(model.RoleAssistant, part).ToolCalls(); len(calls) > 0 && strings.TrimSpace(calls[0].Args) != "" {
		arguments = strings.TrimSpace(calls[0].Args)
	}
	if !json.Valid([]byte(arguments)) {
		return chatGPTFunctionCallInput{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: tool call arguments are not valid JSON")
	}
	return chatGPTFunctionCallInput{Type: "function_call", CallID: callID, Name: name, Arguments: arguments}, nil
}

func chatGPTToolResultOutput(result model.ToolResultPart, audio bool) (any, error) {
	if len(result.Content) == 0 {
		return "{}", nil
	}
	plain := make([]string, 0, len(result.Content))
	content := make([]any, 0, len(result.Content))
	hasMedia := false
	for _, part := range result.Content {
		switch part.Kind {
		case model.PartKindText:
			if part.Text == nil {
				continue
			}
			plain = append(plain, part.Text.Text)
			content = append(content, chatGPTInputText{Type: "input_text", Text: part.Text.Text})
		case model.PartKindJSON:
			raw := strings.TrimSpace(string(part.JSONValue()))
			if raw == "" {
				raw = "{}"
			}
			if !json.Valid([]byte(raw)) {
				return nil, errorcode.New(errorcode.InvalidArgument, "chatgpt: tool result contains invalid JSON")
			}
			plain = append(plain, raw)
			content = append(content, chatGPTInputText{Type: "input_text", Text: raw})
		case model.PartKindMedia:
			media, err := responsesMedia(part, audio)
			if err != nil {
				return nil, err
			}
			hasMedia = true
			content = append(content, media)
		default:
			return nil, errorcode.New(errorcode.Unsupported, fmt.Sprintf("chatgpt: tool result contains unsupported part %q", part.Kind))
		}
	}
	if !hasMedia {
		return strings.Join(plain, "\n"), nil
	}
	return content, nil
}

type chatGPTUsage struct {
	reported           bool
	InputTokens        int                      `json:"input_tokens"`
	OutputTokens       int                      `json:"output_tokens"`
	TotalTokens        int                      `json:"total_tokens"`
	InputTokenDetails  openAIInputTokenDetails  `json:"input_tokens_details"`
	OutputTokenDetails openAIOutputTokenDetails `json:"output_tokens_details"`
}

func (u chatGPTUsage) toKernelUsage() model.Usage {
	total := u.TotalTokens
	if total == 0 {
		total = u.InputTokens + u.OutputTokens
	}
	usage := model.Usage{
		CacheReadAccounting: model.CacheReadIncluded,
		PromptTokens:        u.InputTokens,
		CompletionTokens:    u.OutputTokens,
		ReasoningTokens:     u.OutputTokenDetails.ReasoningTokens,
		TotalTokens:         total,
	}
	if cached := u.InputTokenDetails.CachedTokens; cached != nil {
		usage.CachedInputTokens = *cached
		usage.CachedInputTokensReported = true
	}
	return usageWithPresence(usage, u.reported)
}

type chatGPTErrorPayload struct {
	Param   json.RawMessage `json:"param,omitempty"`
	Type    string          `json:"type"`
	Code    string          `json:"code"`
	Message string          `json:"message"`
}

type chatGPTIncompleteDetails struct {
	Reason string `json:"reason"`
}

type chatGPTOutputContent struct {
	Type        string                 `json:"type"`
	Text        string                 `json:"text"`
	Refusal     string                 `json:"refusal,omitempty"`
	Annotations []chatGPTURLAnnotation `json:"annotations,omitempty"`
}

type chatGPTURLAnnotation struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

type chatGPTOutputItem struct {
	Status           string                    `json:"status"`
	Namespace        string                    `json:"namespace,omitempty"`
	ID               string                    `json:"id"`
	Type             string                    `json:"type"`
	CallID           string                    `json:"call_id"`
	Name             string                    `json:"name"`
	Arguments        string                    `json:"arguments"`
	EncryptedContent string                    `json:"encrypted_content"`
	Summary          []chatGPTReasoningSummary `json:"summary"`
	Content          []chatGPTOutputContent    `json:"content"`
}

type chatGPTResponseWire struct {
	Model             string                    `json:"model"`
	Status            string                    `json:"status"`
	Output            []chatGPTOutputItem       `json:"output"`
	Citations         []string                  `json:"citations,omitempty"`
	IncompleteDetails *chatGPTIncompleteDetails `json:"incomplete_details"`
	Usage             *chatGPTUsage             `json:"usage"`
	Error             *chatGPTErrorPayload      `json:"error"`
}

type chatGPTStreamWire struct {
	ContentIndex int                   `json:"content_index"`
	Annotation   *chatGPTURLAnnotation `json:"annotation"`
	Param        json.RawMessage       `json:"param,omitempty"`
	Type         string                `json:"type"`
	Delta        string                `json:"delta"`
	ItemID       string                `json:"item_id"`
	OutputIndex  int                   `json:"output_index"`
	SummaryIndex *int                  `json:"summary_index"`
	Item         *chatGPTOutputItem    `json:"item"`
	Response     *chatGPTResponseWire  `json:"response"`
	Error        *chatGPTErrorPayload  `json:"error"`
	Code         string                `json:"code"`
	Message      string                `json:"message"`
}

type chatGPTOutputSlot struct {
	kind                    string
	id                      string
	callID                  string
	name                    string
	text                    strings.Builder
	reasoning               strings.Builder
	content                 []chatGPTOutputContent
	annotations             map[int][]chatGPTURLAnnotation
	arguments               strings.Builder
	encryptedContent        string
	reasoningSummaryIndex   int
	reasoningSummaryIndexed bool
	plainReasoning          bool
}

type chatGPTAccumulator struct {
	slots          map[int]*chatGPTOutputSlot
	itemIndexes    map[string]int
	hasToolCall    bool
	hasRefusal     bool
	replayProvider string
	plainReasoning bool
}

func newOpenAIResponsesAccumulator(replayProvider string) *chatGPTAccumulator {
	return &chatGPTAccumulator{
		slots:          map[int]*chatGPTOutputSlot{},
		itemIndexes:    map[string]int{},
		replayProvider: strings.ToLower(strings.TrimSpace(replayProvider)),
	}
}

func (a *chatGPTAccumulator) slot(index int, itemID string, kind string) *chatGPTOutputSlot {
	if mapped, ok := a.itemIndexes[strings.TrimSpace(itemID)]; ok {
		index = mapped
	}
	entry := a.slots[index]
	if entry == nil {
		entry = &chatGPTOutputSlot{}
		a.slots[index] = entry
	}
	if itemID = strings.TrimSpace(itemID); itemID != "" {
		a.itemIndexes[itemID] = index
		entry.id = itemID
	}
	if kind != "" {
		entry.kind = kind
	}
	return entry
}

func (a *chatGPTAccumulator) applyItem(item chatGPTOutputItem, index int) {
	entry := a.slot(index, item.ID, item.Type)
	switch item.Type {
	case "reasoning":
		entry.encryptedContent = strings.TrimSpace(item.EncryptedContent)
		if summary := chatGPTSummaryText(item.Summary); summary != "" {
			entry.reasoning.Reset()
			entry.reasoning.WriteString(summary)
		}
		if a.plainReasoning {
			var text strings.Builder
			for _, content := range item.Content {
				if content.Type == "reasoning_text" {
					text.WriteString(content.Text)
				}
			}
			if text.Len() > 0 {
				entry.reasoning.Reset()
				entry.reasoning.WriteString(text.String())
				entry.plainReasoning = true
			}
		}
	case "message":
		for i, content := range item.Content {
			for _, annotation := range content.Annotations {
				entry.addAnnotation(i, annotation)
			}
			if content.Type == "refusal" {
				a.hasRefusal = true
			}
		}
		if text := chatGPTOutputTextContent(item.Content); text != "" {
			entry.text.Reset()
			entry.text.WriteString(text)
			entry.content = item.Content
		}
	case "function_call":
		a.hasToolCall = true
		entry.callID = strings.TrimSpace(item.CallID)
		entry.name = strings.TrimSpace(item.Name)
		if item.Arguments != "" {
			entry.arguments.Reset()
			entry.arguments.WriteString(item.Arguments)
		}
	}
}

func chatGPTSummaryText(parts []chatGPTReasoningSummary) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Type == "summary_text" && part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func chatGPTOutputTextContent(parts []chatGPTOutputContent) string {
	var out strings.Builder
	for _, part := range parts {
		switch part.Type {
		case "output_text":
			out.WriteString(part.Text)
		case "refusal":
			out.WriteString(part.Refusal)
		}
	}
	return out.String()
}

// An annotation may arrive separately, in a done item, or again at completion.
// Keep distinct ranges for the same source and resolve offsets against final text.
func (entry *chatGPTOutputSlot) addAnnotation(index int, a chatGPTURLAnnotation) {
	if a.Type != "url_citation" || strings.TrimSpace(a.URL) == "" || index < 0 {
		return
	}
	if entry.annotations == nil {
		entry.annotations = make(map[int][]chatGPTURLAnnotation)
	}
	for _, old := range entry.annotations[index] {
		if old.URL == a.URL && old.StartIndex == a.StartIndex && old.EndIndex == a.EndIndex {
			return
		}
	}
	entry.annotations[index] = append(entry.annotations[index], a)
}

func (entry *chatGPTOutputSlot) citations() []model.Citation {
	if len(entry.annotations) == 0 {
		return nil
	}
	parts := entry.content
	if len(parts) == 0 {
		parts = []chatGPTOutputContent{{Type: "output_text", Text: entry.text.String()}}
	}
	text := chatGPTOutputTextContent(parts)
	citations := make([]model.Citation, 0)
	offset := 0
	annotationIndex := 0
	for i, part := range parts {
		if part.Type != "output_text" {
			continue
		}
		for _, annotation := range entry.annotations[i] {
			start, end, ok := providerCharacterRangeToBytes(part.Text, annotation.StartIndex, annotation.EndIndex)
			if !ok {
				continue
			}
			citations = append(citations, model.Citation{
				StartIndex: offset + start,
				EndIndex:   offset + end,
				Sources: []model.CitationSource{{
					RefID: fmt.Sprintf("annotation-%d", annotationIndex),
					Title: strings.TrimSpace(annotation.Title),
					URL:   strings.TrimSpace(annotation.URL),
				}},
			})
			annotationIndex++
		}
		offset += len(part.Text)
	}
	return model.NormalizeCitations(text, citations)
}

func (a *chatGPTAccumulator) appendText(event chatGPTStreamWire) {
	if event.Type == "response.refusal.delta" {
		a.hasRefusal = true
	}
	a.slot(event.OutputIndex, event.ItemID, "message").text.WriteString(event.Delta)
}

func (a *chatGPTAccumulator) appendReasoning(event chatGPTStreamWire) string {
	entry := a.slot(event.OutputIndex, event.ItemID, "reasoning")
	if a.plainReasoning && event.Type == "response.reasoning_text.delta" {
		entry.plainReasoning = true
	}
	delta := event.Delta
	if event.SummaryIndex != nil {
		if entry.reasoningSummaryIndexed && entry.reasoningSummaryIndex != *event.SummaryIndex &&
			entry.reasoning.Len() > 0 && !strings.HasSuffix(entry.reasoning.String(), "\n") && !strings.HasPrefix(delta, "\n") {
			delta = "\n" + delta
		}
		entry.reasoningSummaryIndex = *event.SummaryIndex
		entry.reasoningSummaryIndexed = true
	}
	entry.reasoning.WriteString(delta)
	return delta
}

func (a *chatGPTAccumulator) appendArguments(event chatGPTStreamWire) {
	a.hasToolCall = true
	a.slot(event.OutputIndex, event.ItemID, "function_call").arguments.WriteString(event.Delta)
}

func (a *chatGPTAccumulator) message(allowToolRepair bool) (model.Message, error) {
	indexes := make([]int, 0, len(a.slots))
	for index := range a.slots {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	parts := make([]model.Part, 0, len(indexes))
	for _, index := range indexes {
		entry := a.slots[index]
		switch entry.kind {
		case "reasoning":
			visible := entry.reasoning.String()
			token := strings.TrimSpace(entry.encryptedContent)
			if visible == "" && token == "" {
				continue
			}
			visibility := model.ReasoningVisibilityVisible
			if visible == "" {
				visibility = model.ReasoningVisibilityTokenOnly
			}
			part := model.NewReasoningPart(visible, visibility)
			if token != "" && part.Reasoning != nil {
				part.Reasoning.Replay = &model.ReplayMeta{Provider: a.replayProvider, Kind: chatGPTReplayKind, Token: token}
			} else if entry.plainReasoning && part.Reasoning != nil {
				part.Reasoning.Replay = &model.ReplayMeta{Provider: a.replayProvider, Kind: openAIResponsesReplayKindText}
				if entry.id != "" {
					raw, _ := json.Marshal(entry.id)
					part.Reasoning.ProviderDetails = map[string]json.RawMessage{openAIResponsesReasoningItemID: raw}
				}
			}
			parts = append(parts, part)
		case "message":
			if entry.text.Len() > 0 {
				parts = append(parts, model.NewTextPartWithCitations(entry.text.String(), entry.citations()))
			}
		case "function_call":
			callID := strings.TrimSpace(entry.callID)
			name := strings.TrimSpace(entry.name)
			if !allowToolRepair && (callID == "" || name == "") {
				return model.Message{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: streamed tool call requires id and name")
			}
			arguments := strings.TrimSpace(entry.arguments.String())
			if arguments == "" {
				arguments = "{}"
			}
			if !allowToolRepair && !json.Valid([]byte(arguments)) {
				return model.Message{}, errorcode.New(errorcode.InvalidArgument, "chatgpt: streamed tool arguments are not valid JSON")
			}
			// Preserve malformed proposals for Chat's pre-dispatch validation.
			// NewToolUsePart wraps invalid raw JSON for safe transport in the SDK.
			parts = append(parts, model.NewToolUsePart(callID, name, json.RawMessage(arguments)))
		}
	}
	return model.NewMessage(model.RoleAssistant, parts...), nil
}

func chatGPTFinishReason(response *chatGPTResponseWire, hasToolCall, hasRefusal bool) (model.FinishReason, string) {
	reason := ""
	if response != nil && response.IncompleteDetails != nil {
		reason = strings.TrimSpace(response.IncompleteDetails.Reason)
	}
	switch reason {
	case "max_output_tokens":
		return model.FinishReasonLength, reason
	case "content_filter":
		return model.FinishReasonContentFilter, reason
	case "":
		if response != nil && response.Status == "incomplete" {
			return model.FinishReasonUnknown, "incomplete"
		}
		if hasRefusal {
			return model.FinishReasonRefusal, ""
		}
		if hasToolCall {
			return model.FinishReasonToolCalls, ""
		}
		return model.FinishReasonStop, ""
	default:
		if hasToolCall {
			return model.FinishReasonToolCalls, reason
		}
		return model.FinishReasonUnknown, reason
	}
}

func (u *chatGPTUsage) UnmarshalJSON(data []byte) error {
	type wire chatGPTUsage
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*u = chatGPTUsage(decoded)
	u.reported = reportedTokenFields(data)
	return nil
}
