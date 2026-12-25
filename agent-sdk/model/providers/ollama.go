package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
)

type ollamaLLM struct {
	name                string
	provider            string
	baseURL             string
	client              *http.Client
	auth                AuthConfig
	token               string
	headers             map[string]string
	userAgent           string
	requestTimeout      time.Duration
	firstEventTimeout   time.Duration
	maxOutputTok        int
	contextWindowTokens int
	maxInputTokens      int
	reasoningMode       string
	imageInput          bool
}

type ollamaChatRequest struct {
	Model    string               `json:"model"`
	Messages []ollamaChatMessage  `json:"messages"`
	Tools    []openAICompatTool   `json:"tools,omitempty"`
	Stream   bool                 `json:"stream"`
	Format   any                  `json:"format,omitempty"`
	Think    *ollamaThinkParam    `json:"think,omitempty"`
	Options  *ollamaRequestOption `json:"options,omitempty"`
}

type ollamaThinkParam struct {
	enabled *bool
	level   string
}

func (p ollamaThinkParam) MarshalJSON() ([]byte, error) {
	if p.enabled != nil {
		return json.Marshal(*p.enabled)
	}
	if p.level != "" {
		return json.Marshal(p.level)
	}
	return []byte("null"), nil
}

type ollamaRequestOption struct {
	NumPredict int `json:"num_predict,omitempty"`
}

type ollamaChatMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content,omitempty"`
	Thinking  string           `json:"thinking,omitempty"`
	Images    []string         `json:"images,omitempty"`
	ToolCalls []ollamaToolCall `json:"tool_calls,omitempty"`
	ToolName  string           `json:"tool_name,omitempty"`
}

type ollamaToolCall struct {
	Function ollamaToolCallContent `json:"function"`
}

type ollamaToolCallContent struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type ollamaChatResponse struct {
	usageReported   bool
	Model           string            `json:"model"`
	Message         ollamaChatMessage `json:"message"`
	Done            bool              `json:"done"`
	DoneReason      string            `json:"done_reason"`
	PromptEvalCount int               `json:"prompt_eval_count"`
	EvalCount       int               `json:"eval_count"`
}

// newOllama returns a native Ollama /api/chat client.
func newOllama(cfg Config, token string) model.LLM {
	if strings.EqualFold(strings.TrimSpace(cfg.ReasoningMode), "none") &&
		len(cfg.ReasoningLevels) > 0 {
		// Explicit levels retain the compatible boolean control contract.
		cfg.ReasoningMode = "toggle"
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if strings.HasSuffix(strings.ToLower(baseURL), "/v1") {
		baseURL = baseURL[:len(baseURL)-len("/v1")]
	}
	return &ollamaLLM{
		name:                cfg.Model,
		provider:            cfg.Provider,
		baseURL:             baseURL,
		client:              coalesceHTTPClient(cfg.HTTPClient),
		auth:                cfg.Auth,
		token:               token,
		headers:             cloneHeaders(cfg.Headers),
		userAgent:           cfg.UserAgent,
		requestTimeout:      cfg.Timeout,
		firstEventTimeout:   normalizeStreamFirstEventTimeout(cfg.StreamFirstEventTimeout),
		maxOutputTok:        cfg.MaxOutputTok,
		contextWindowTokens: cfg.ContextWindowTokens,
		maxInputTokens:      cfg.MaxInputTokens,
		reasoningMode:       cfg.ReasoningMode,
		imageInput:          cfg.ImageInput,
	}
}

func (l *ollamaLLM) Name() string {
	return l.name
}

func (l *ollamaLLM) ProviderName() string {
	return l.provider
}

func (l *ollamaLLM) ContextWindowTokens() int {
	return l.contextWindowTokens
}

func (l *ollamaLLM) MaxInputTokens() int {
	return l.maxInputTokens
}

func (l *ollamaLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if req == nil {
			yield(nil, fmt.Errorf("model: request is nil"))
			return
		}

		payload := ollamaChatRequest{
			Model:    l.name,
			Messages: l.fromKernelMessages(req.Instructions, req.Messages),
			Tools:    fromKernelTools(model.FunctionToolDefinitions(req.Tools), false),
			Stream:   req.Stream,
		}
		// Ollama's native chat protocol has no tool-choice control.
		if req.DisableTools {
			payload.Tools = nil
		}
		if think := ollamaThinkValue(req.Reasoning, l.reasoningMode); think != nil {
			payload.Think = think
		}
		if l.maxOutputTok > 0 {
			payload.Options = &ollamaRequestOption{NumPredict: l.maxOutputTok}
		}
		applyOllamaOutput(&payload, req.Output)
		raw, err := json.Marshal(payload)
		if err != nil {
			yield(nil, err)
			return
		}

		runCtx := ctx
		var cancelStream context.CancelCauseFunc
		if req.Stream {
			runCtx, cancelStream = context.WithCancelCause(ctx)
			defer cancelStream(nil)
		} else if l.requestTimeout > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(ctx, l.requestTimeout)
			defer cancel()
		}

		httpReq, err := http.NewRequestWithContext(runCtx, http.MethodPost, l.baseURL+"/api/chat", bytes.NewReader(raw))
		if err != nil {
			yield(nil, err)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		setUserAgent(httpReq, l.userAgent)
		if l.auth.Type != "" && l.auth.Type != model.AuthNone {
			applyDefaultAuthHeader(httpReq, Config{API: model.APIOllama, Auth: l.auth}, l.token, false)
		}
		applyConfiguredHeaders(httpReq, l.headers)

		resp, err := l.client.Do(httpReq)
		if err != nil {
			yield(nil, err)
			return
		}
		if resp.StatusCode >= 300 {
			defer resp.Body.Close()
			yield(nil, statusError(resp))
			return
		}

		if !req.Stream {
			defer resp.Body.Close()
			var out ollamaChatResponse
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				yield(nil, err)
				return
			}
			model.RecordInvocationUsage(ctx, ollamaUsage(out))
			finishReason, err := ollamaTerminalFinishReason(out.Done, out.DoneReason)
			if err != nil {
				yield(nil, err)
				return
			}
			msg, err := ollamaToKernelMessage(out.Message)
			if err != nil {
				yield(nil, err)
				return
			}
			yield(&model.StreamEvent{
				Type: model.StreamEventTurnDone,
				Response: &model.Response{
					Message:              msg,
					TurnComplete:         true,
					StepComplete:         true,
					Status:               model.ResponseStatusCompleted,
					FinishReason:         finishReason,
					RawFinishReason:      out.DoneReason,
					FinishReasonReported: true,
					Model:                out.Model,
					Provider:             l.provider,
					Usage:                ollamaUsage(out),
				},
			}, nil)
			return
		}

		acc := ollamaAccumulator{
			toolCalls: []model.ToolCall{},
		}
		var (
			usage      model.Usage
			modelID    = l.name
			stopped    bool
			done       bool
			doneReason string
		)
		if err := readOllamaStream(runCtx, cancelStream, resp.Body, l.firstEventTimeout, func(chunk ollamaChatResponse) error {
			if chunk.Done {
				done = true
				doneReason = chunk.DoneReason
			}
			if strings.TrimSpace(chunk.Model) != "" {
				modelID = chunk.Model
			}
			if one := ollamaUsage(chunk); one.IsReported() {
				usage = one
				model.RecordInvocationUsage(ctx, usage)
			}
			if text := chunk.Message.Thinking; text != "" {
				acc.reasoning.WriteString(text)
				if !yield(&model.StreamEvent{
					Type:      model.StreamEventPartDelta,
					PartDelta: &model.PartDelta{Kind: model.PartKindReasoning, TextDelta: text},
				}, nil) {
					stopped = true
					return errStopSSE
				}
			}
			if text := chunk.Message.Content; text != "" {
				acc.text.WriteString(text)
				if !yield(&model.StreamEvent{
					Type:      model.StreamEventPartDelta,
					PartDelta: &model.PartDelta{Kind: model.PartKindText, TextDelta: text},
				}, nil) {
					stopped = true
					return errStopSSE
				}
			}
			if len(chunk.Message.ToolCalls) > 0 {
				calls, err := ollamaToolCallsToKernel(chunk.Message.ToolCalls)
				if err != nil {
					return err
				}
				acc.toolCalls = append(acc.toolCalls, calls...)
				for range calls {
					if !yield(&model.StreamEvent{Type: model.StreamEventPartDelta,
						PartDelta: &model.PartDelta{Kind: model.PartKindToolUse}}, nil) {
						stopped = true
						return errStopSSE
					}
				}
			}
			return nil
		}); err != nil {
			if stopped && errors.Is(err, errStopSSE) {
				return
			}
			yield(nil, err)
			return
		}
		finishReason, err := ollamaTerminalFinishReason(done, doneReason)
		if err != nil {
			yield(nil, err)
			return
		}

		yield(&model.StreamEvent{
			Type: model.StreamEventTurnDone,
			Response: &model.Response{
				Message:              model.MessageFromAssistantParts(acc.text.String(), acc.reasoning.String(), dedupToolCalls(acc.toolCalls)),
				TurnComplete:         true,
				StepComplete:         true,
				Status:               model.ResponseStatusCompleted,
				FinishReason:         finishReason,
				RawFinishReason:      doneReason,
				FinishReasonReported: true,
				Model:                modelID,
				Provider:             l.provider,
				Usage:                usage,
			},
		}, nil)
	}
}

// Older Ollama servers omit done_reason on successful responses. Every
// nonempty reason must be a known natural stop before content is committed.
func ollamaTerminalFinishReason(done bool, reason string) (model.FinishReason, error) {
	if !done {
		return model.FinishReasonUnknown, fmt.Errorf("model: ollama response ended before done: %w", io.ErrUnexpectedEOF)
	}
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "", "stop":
		return model.FinishReasonStop, nil
	case "length":
		return model.FinishReasonLength, &model.TerminalResponseError{Detail: "model: ollama response reached output length limit"}
	default:
		return model.FinishReasonUnknown, &model.TerminalResponseError{Detail: fmt.Sprintf("model: ollama response ended with unknown done_reason %q", reason)}
	}
}

type ollamaAccumulator struct {
	text      strings.Builder
	reasoning strings.Builder
	toolCalls []model.ToolCall
}

// readOllamaStream owns the response body. Decode and callbacks stay on the
// iterator's goroutine. On cancellation, closing the HTTP body interrupts Read.
func readOllamaStream(ctx context.Context, cancel context.CancelCauseFunc, body io.ReadCloser, timeout time.Duration, onChunk func(ollamaChatResponse) error) error {
	closed := make(chan struct{})
	stopClose := context.AfterFunc(ctx, func() {
		_ = body.Close()
		close(closed)
	})
	defer func() {
		if stopClose() {
			_ = body.Close()
		} else {
			<-closed
		}
	}()

	var firstEvent *time.Timer
	timedOut := make(chan struct{})
	if timeout > 0 {
		firstEvent = time.AfterFunc(timeout, func() {
			cancel(newStreamFirstEventTimeoutError(timeout))
			close(timedOut)
		})
	}
	dec := json.NewDecoder(body)
	for {
		var chunk ollamaChatResponse
		err := dec.Decode(&chunk)
		if firstEvent != nil {
			if !firstEvent.Stop() {
				<-timedOut
			}
			firstEvent = nil
		}
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if err := onChunk(chunk); err != nil {
			return err
		}
	}
}

func (l *ollamaLLM) fromKernelMessages(instructions []model.Part, messages []model.Message) []ollamaChatMessage {
	if len(instructions) > 0 {
		messages = append([]model.Message{model.NewMessage(model.RoleSystem, instructions...)}, messages...)
	}
	out := make([]ollamaChatMessage, 0, len(messages))
	var pendingToolMedia []ollamaChatMessage
	for _, msg := range messages {
		if msg.Role != model.RoleTool {
			out = append(out, pendingToolMedia...)
			pendingToolMedia = nil
		}
		converted := l.fromKernelMessage(msg)
		if msg.Role == model.RoleTool && len(inlineToolResultImages(msg)) > 0 {
			// Ollama keeps images separate from a message's text, so one
			// message cannot represent an interleaved tool result. Send the
			// function reply first, followed by ordered user-role parts.
			converted.Images = nil
			converted.Content = "Multimodal result follows in associated messages."
			for _, result := range msg.ToolResults() {
				for index, part := range result.Content {
					bridge := ollamaChatMessage{Role: string(model.RoleUser), Content: fmt.Sprintf("%s, part %d: ", toolResultEvidenceLabel(result.ToolUseID, result.Name), index+1)}
					switch part.Kind {
					case model.PartKindText:
						if part.Text != nil {
							bridge.Content += part.Text.Text
						}
					case model.PartKindJSON:
						if part.JSON != nil {
							bridge.Content += string(part.JSON.Value)
						}
					case model.PartKindMedia:
						if part.Media != nil && part.Media.Modality == model.MediaModalityImage && part.Media.Source.Kind == model.MediaSourceInline {
							bridge.Images = []string{part.Media.Source.Data}
						}
					default:
						continue
					}
					pendingToolMedia = append(pendingToolMedia, bridge)
				}
			}
		}
		out = append(out, converted)
	}
	return append(out, pendingToolMedia...)
}

func (l *ollamaLLM) fromKernelMessage(msg model.Message) ollamaChatMessage {
	if resp := msg.ToolResponse(); resp != nil {
		raw, _ := json.Marshal(resp.Result)
		content := string(raw)
		if rawText, ok := toolResultText(msg); ok {
			content = rawText
		}
		chat := ollamaChatMessage{
			Role:     string(model.RoleTool),
			Content:  content,
			ToolName: resp.Name,
		}
		for _, image := range inlineToolResultImages(msg) {
			chat.Images = append(chat.Images, image.Source.Data)
		}
		return chat
	}

	chat := ollamaChatMessage{
		Role:     string(msg.Role),
		Content:  msg.TextContent(),
		Thinking: strings.TrimSpace(msg.ReasoningText()),
	}
	if msg.Role == model.RoleUser {
		contentParts := model.ContentPartsFromParts(msg.Parts)
		chat.Content = msg.TextContent()
		for _, part := range contentParts {
			if part.Type == model.ContentPartImage && strings.TrimSpace(part.Data) != "" {
				chat.Images = append(chat.Images, part.Data)
			}
		}
	}
	calls := msg.ToolCalls()
	if len(calls) == 0 {
		return chat
	}
	chat.ToolCalls = make([]ollamaToolCall, 0, len(calls))
	for _, call := range calls {
		args := strings.TrimSpace(call.Args)
		if args == "" {
			args = "{}"
		}
		chat.ToolCalls = append(chat.ToolCalls, ollamaToolCall{
			Function: ollamaToolCallContent{
				Name:      call.Name,
				Arguments: json.RawMessage(args),
			},
		})
	}
	return chat
}

func ollamaThinkValue(cfg model.ReasoningConfig, reasoningMode string) *ollamaThinkParam {
	effort := strings.ToLower(strings.TrimSpace(cfg.Effort))
	if effort == "" {
		return nil
	}
	if effort == "none" {
		// No advertised selector: canonical none preserves the provider
		// default rather than claiming a supported disable control.
		if strings.EqualFold(strings.TrimSpace(reasoningMode), "none") {
			return nil
		}
		enabled := false
		return &ollamaThinkParam{enabled: &enabled}
	}
	if strings.EqualFold(strings.TrimSpace(reasoningMode), "effort") {
		return &ollamaThinkParam{level: effort}
	}
	enabled := true
	return &ollamaThinkParam{enabled: &enabled}
}

func applyOllamaOutput(payload *ollamaChatRequest, output *model.OutputSpec) {
	if payload == nil || output == nil {
		return
	}
	if output.MaxOutputTokens > 0 {
		if payload.Options == nil {
			payload.Options = &ollamaRequestOption{}
		}
		payload.Options.NumPredict = output.MaxOutputTokens
	}
	switch output.Mode {
	case model.OutputModeJSON:
		payload.Format = "json"
	case model.OutputModeSchema:
		if len(output.JSONSchema) > 0 {
			payload.Format = cloneAnyMap(output.JSONSchema)
		} else {
			payload.Format = "json"
		}
	}
	if payload.Format != nil && payload.Think == nil {
		enabled := false
		payload.Think = &ollamaThinkParam{enabled: &enabled}
	}
}

func ollamaUsage(resp ollamaChatResponse) model.Usage {
	total := resp.PromptEvalCount + resp.EvalCount
	return usageWithPresence(model.Usage{
		PromptTokens:     resp.PromptEvalCount,
		CompletionTokens: resp.EvalCount,
		TotalTokens:      total,
	}, resp.usageReported)
}

func ollamaToKernelMessage(msg ollamaChatMessage) (model.Message, error) {
	if len(msg.ToolCalls) == 0 {
		return model.MessageFromAssistantParts(msg.Content, msg.Thinking, nil), nil
	}
	calls, err := ollamaToolCallsToKernel(msg.ToolCalls)
	if err != nil {
		return model.Message{}, err
	}
	return model.MessageFromAssistantParts(msg.Content, msg.Thinking, calls), nil
}

func ollamaToolCallsToKernel(calls []ollamaToolCall) ([]model.ToolCall, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	out := make([]model.ToolCall, 0, len(calls))
	for idx, call := range calls {
		name := strings.TrimSpace(call.Function.Name)
		if name == "" {
			continue
		}
		args := strings.TrimSpace(string(call.Function.Arguments))
		if args == "" {
			args = "{}"
		}
		out = append(out, model.ToolCall{
			ID:   fmt.Sprintf("ollama-call-%d", idx),
			Name: name,
			Args: args,
		})
	}
	return out, nil
}

func (r *ollamaChatResponse) UnmarshalJSON(data []byte) error {
	type wire ollamaChatResponse
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = ollamaChatResponse(decoded)
	_, prompt := fields["prompt_eval_count"]
	_, output := fields["eval_count"]
	r.usageReported = prompt || output
	return nil
}

// RequestTimeout reports the configured per-request budget; zero selects the SDK default.
func (l *ollamaLLM) RequestTimeout() time.Duration { return l.requestTimeout }
