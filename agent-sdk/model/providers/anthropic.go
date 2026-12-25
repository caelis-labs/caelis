package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

const anthropicReplayKindThinkingSignature = "thinking_signature"

const defaultAnthropicBaseURL = "https://api.anthropic.com"
const anthropicThinkingBindingBeta = "thinking-binding-controls-2026-08-01"

type anthropicProviderDefaults struct {
	provider     string
	baseURL      string
	maxOutputTok int
	deepSeek     bool
	promptCache  bool
}

type anthropicSDKLLM struct {
	name                string
	provider            string
	client              anthropic.Client
	requestTimeout      time.Duration
	maxOutputTok        int
	contextWindowTokens int
	maxInputTokens      int
	imageInput          bool
	deepSeek            bool
	promptCache         bool
}

func newAnthropic(cfg Config, token string) model.LLM {
	return newAnthropicWithDefaults(cfg, token, anthropicProviderDefaults{
		baseURL:     defaultAnthropicBaseURL,
		promptCache: true,
	})
}

func newAnthropicWithDefaults(cfg Config, token string, defaults anthropicProviderDefaults) model.LLM {
	if strings.TrimSpace(cfg.Provider) == "" && strings.TrimSpace(defaults.provider) != "" {
		cfg.Provider = strings.TrimSpace(defaults.provider)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaults.baseURL
	}
	baseURL = anthropicSDKBaseURL(baseURL)
	maxTok := cfg.MaxOutputTok
	if maxTok <= 0 && defaults.maxOutputTok > 0 {
		maxTok = defaults.maxOutputTok
	}
	if maxTok <= 0 {
		maxTok = 1024
	}
	opts := make([]option.RequestOption, 0, 8+len(cfg.Headers))
	if strings.TrimSpace(cfg.Auth.HeaderKey) != "" {
		opts = append(opts, option.WithoutEnvironmentDefaults())
	}
	// Core owns retries so every HTTP attempt crosses admission, timing and
	// accounting.
	opts = append(opts, option.WithMaxRetries(0), option.WithBaseURL(baseURL))
	opts = append(opts, option.WithHTTPClient(coalesceHTTPClient(cfg.HTTPClient)))
	opts = append(opts, anthropicAuthOptions(cfg, token)...)
	for key, value := range cfg.Headers {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			continue
		}
		opts = append(opts, option.WithHeader(key, value))
	}
	if isAnthropicPrefixBoundThinkingModel(cfg.Model) {
		betas := []string{anthropicThinkingBindingBeta}
		for key, value := range cfg.Headers {
			if strings.EqualFold(strings.TrimSpace(key), "anthropic-beta") && strings.TrimSpace(value) != "" {
				betas = append(betas, strings.TrimSpace(value))
			}
		}
		opts = append(opts, option.WithHeader("anthropic-beta", strings.Join(betas, ",")))
	}
	return &anthropicSDKLLM{
		name:                cfg.Model,
		provider:            cfg.Provider,
		client:              anthropic.NewClient(opts...),
		requestTimeout:      cfg.Timeout,
		maxOutputTok:        maxTok,
		contextWindowTokens: cfg.ContextWindowTokens,
		maxInputTokens:      cfg.MaxInputTokens,
		imageInput:          cfg.ImageInput,
		deepSeek:            defaults.deepSeek,
		promptCache:         defaults.promptCache,
	}
}

func (l *anthropicSDKLLM) Name() string {
	return l.name
}

func (l *anthropicSDKLLM) ProviderName() string {
	return l.provider
}

func (l *anthropicSDKLLM) ContextWindowTokens() int {
	return l.contextWindowTokens
}

func (l *anthropicSDKLLM) MaxInputTokens() int {
	return l.maxInputTokens
}

func (l *anthropicSDKLLM) UsesProviderExecutedTools(req *model.Request) bool {
	if l == nil || req == nil || req.DisableTools {
		return false
	}
	return anthropicUsesProviderExecutedTools(req.Tools)
}

func (l *anthropicSDKLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if req == nil {
			yield(nil, fmt.Errorf("model: request is nil"))
			return
		}
		params, err := l.buildRequestWithContext(ctx, req)
		if err != nil {
			yield(nil, err)
			return
		}
		allowInBandRecovery := !l.UsesProviderExecutedTools(req)
		if req.Stream {
			l.generateStreaming(ctx, params, allowInBandRecovery, yield)
			return
		}
		l.generateNonStreaming(ctx, params, allowInBandRecovery, yield)
	}
}

func (l *anthropicSDKLLM) generateNonStreaming(ctx context.Context, params anthropic.MessageNewParams, allowInBandRecovery bool, yield func(*model.StreamEvent, error) bool) {
	runCtx := ctx
	cancel := func() {}
	if l.requestTimeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, l.requestTimeout)
	}
	defer cancel()

	opts := []option.RequestOption(nil)
	if l.requestTimeout > 0 {
		opts = append(opts, option.WithRequestTimeout(l.requestTimeout))
	}
	resp, err := l.client.Messages.New(runCtx, params, opts...)
	if err != nil {
		yield(nil, classifyAnthropicGenerationError(err, allowInBandRecovery))
		return
	}
	if resp != nil {
		model.RecordInvocationUsage(runCtx, anthropicUsageToKernel(resp.Usage))
		if err := anthropicOverflowStop(resp.StopReason, allowInBandRecovery); err != nil {
			yield(nil, err)
			return
		}
	}
	msg, finishReason, rawFinishReason, usage, err := anthropicMessageToKernel(l.provider, resp)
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
			FinishReasonReported: resp.JSON.StopReason.Valid(),
			RawFinishReason:      rawFinishReason,
			Model:                resp.Model,
			Provider:             l.provider,
			Usage:                usage,
		},
	}, nil)
}

func (l *anthropicSDKLLM) generateStreaming(ctx context.Context, params anthropic.MessageNewParams, allowInBandRecovery bool, yield func(*model.StreamEvent, error) bool) {
	stream := l.client.Messages.NewStreaming(ctx, params)
	if stream == nil {
		yield(nil, fmt.Errorf("providers: anthropic stream is nil"))
		return
	}
	defer stream.Close()

	acc := anthropic.Message{}
	streamUsage := anthropic.Usage{}
	messageStopped := false
	finishReasonReported := false
	for stream.Next() {
		event := stream.Current()
		if stop, ok := event.AsAny().(anthropic.ContentBlockStopEvent); ok {
			normalizeAccumulatedToolUseInput(&acc, stop)
		}
		if err := acc.Accumulate(event); err != nil {
			yield(nil, err)
			return
		}
		switch ev := event.AsAny().(type) {
		case anthropic.MessageStopEvent:
			messageStopped = true
		case anthropic.MessageDeltaEvent:
			finishReasonReported = finishReasonReported || ev.Delta.JSON.StopReason.Valid()
			acc.Usage = mergeAnthropicUsage(streamUsage, ev.Usage.RawJSON())
			streamUsage = acc.Usage
			model.RecordInvocationUsage(ctx, anthropicUsageToKernel(acc.Usage))
		case anthropic.MessageStartEvent:
			streamUsage = ev.Message.Usage
			model.RecordInvocationUsage(ctx, anthropicUsageToKernel(acc.Usage))
		case anthropic.ContentBlockStartEvent:
			if !l.emitStreamingStartBlock(ev, yield) {
				return
			}
		case anthropic.ContentBlockDeltaEvent:
			if !l.emitStreamingDeltaBlock(ev, acc.Content[ev.Index].Type, yield) {
				return
			}
		}
	}
	if err := stream.Err(); err != nil {
		yield(nil, classifyAnthropicGenerationError(err, allowInBandRecovery))
		return
	}
	if !messageStopped {
		yield(nil, fmt.Errorf("providers: anthropic stream ended before message_stop: %w", io.ErrUnexpectedEOF))
		return
	}
	if err := anthropicOverflowStop(acc.StopReason, allowInBandRecovery); err != nil {
		yield(nil, err)
		return
	}
	msg, finishReason, rawFinishReason, usage, err := anthropicMessageToKernel(l.provider, &acc)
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
			FinishReasonReported: finishReasonReported,
			RawFinishReason:      rawFinishReason,
			Model:                acc.Model,
			Provider:             l.provider,
			Usage:                usage,
		},
	}, nil)
}

func classifyAnthropicGenerationError(err error, allowInBandRecovery bool) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		var header http.Header
		if apiErr.Response != nil {
			header = apiErr.Response.Header
		}
		status := apiErr.StatusCode
		allowOverflowRecovery := true
		// The SDK attaches the successful HTTP status to typed SSE errors.
		if status == http.StatusOK && apiErr.Type() == "invalid_request_error" {
			status = http.StatusBadRequest
			allowOverflowRecovery = allowInBandRecovery
		}
		classified := newProviderHTTPError(status, apiErr.RawJSON(), header, err, nil)
		return classifyProviderRequestError(classified, apiErr.RawJSON(), status, allowOverflowRecovery)
	}
	return err
}

func anthropicOverflowStop(reason anthropic.StopReason, allowRecovery bool) error {
	if reason != anthropic.StopReasonModelContextWindowExceeded {
		return nil
	}
	cause := &model.TerminalResponseError{Detail: "model: anthropic response ended with " + string(reason)}
	if allowRecovery {
		return &model.ContextOverflowError{Cause: cause}
	}
	return cause
}

func normalizeAccumulatedToolUseInput(acc *anthropic.Message, stop anthropic.ContentBlockStopEvent) {
	if acc == nil {
		return
	}
	if stop.Index < 0 || stop.Index >= int64(len(acc.Content)) {
		return
	}
	block := &acc.Content[stop.Index]
	if strings.TrimSpace(block.Type) != "tool_use" || len(block.Input) == 0 || json.Valid(block.Input) {
		return
	}
	block.Input = model.NormalizeToolUseInput(append(json.RawMessage(nil), block.Input...))
}

func (l *anthropicSDKLLM) emitStreamingStartBlock(ev anthropic.ContentBlockStartEvent, yield func(*model.StreamEvent, error) bool) bool {
	switch block := ev.ContentBlock.AsAny().(type) {
	case anthropic.TextBlock:
		return l.emitStreamingTextDelta(int(ev.Index), model.PartKindText, block.Text, yield)
	case anthropic.ThinkingBlock:
		return l.emitStreamingTextDelta(int(ev.Index), model.PartKindReasoning, block.Thinking, yield)
	case anthropic.ToolUseBlock:
		return yield(&model.StreamEvent{Type: model.StreamEventPartDelta,
			PartDelta: &model.PartDelta{Index: int(ev.Index), Kind: model.PartKindToolUse}}, nil)
	default:
		return true
	}
}

func (l *anthropicSDKLLM) emitStreamingDeltaBlock(ev anthropic.ContentBlockDeltaEvent, blockType string, yield func(*model.StreamEvent, error) bool) bool {
	switch delta := ev.Delta.AsAny().(type) {
	case anthropic.TextDelta:
		return l.emitStreamingTextDelta(int(ev.Index), model.PartKindText, delta.Text, yield)
	case anthropic.ThinkingDelta:
		return l.emitStreamingTextDelta(int(ev.Index), model.PartKindReasoning, delta.Thinking, yield)
	case anthropic.InputJSONDelta:
		// Hosted tools also stream input JSON. Only client tool blocks
		// request dispatch; the accumulator retains the hosted blocks.
		if blockType != "tool_use" || delta.PartialJSON == "" {
			return true
		}
		return yield(&model.StreamEvent{Type: model.StreamEventPartDelta,
			PartDelta: &model.PartDelta{Index: int(ev.Index), Kind: model.PartKindToolUse}}, nil)
	default:
		return true
	}
}

func (l *anthropicSDKLLM) emitStreamingTextDelta(index int, kind model.PartKind, text string, yield func(*model.StreamEvent, error) bool) bool {
	if text == "" {
		return true
	}
	return yield(&model.StreamEvent{
		Type: model.StreamEventPartDelta,
		PartDelta: &model.PartDelta{
			Index:     index,
			Kind:      kind,
			TextDelta: text,
		},
	}, nil)
}

func (l *anthropicSDKLLM) buildRequest(req *model.Request) (anthropic.MessageNewParams, error) {
	return l.buildRequestWithContext(context.Background(), req)
}

func (l *anthropicSDKLLM) buildRequestWithContext(ctx context.Context, req *model.Request) (anthropic.MessageNewParams, error) {
	messages := req.Messages
	if isAnthropicPrefixBoundThinkingModel(l.name) && anthropicThinkingOff(req.Reasoning.Effort) {
		// between_tools and disabled cannot use drop_block. Callers
		// may refresh instructions or discover tools, so omit all signed
		// thinking on this wire path rather than replaying an invalid prefix.
		// Canonical history remains intact, including for other models.
		messages = model.CloneMessages(messages)
		for i := range messages {
			messages[i].Parts = slices.DeleteFunc(messages[i].Parts, func(part model.Part) bool {
				return part.Kind == model.PartKindReasoning
			})
		}
	}
	wireMessages, cachePrefixLen := toAnthropicMessagesWithCachePrefix(messages, sdkctx.RequestMessageTail(ctx))
	params := anthropic.MessageNewParams{
		Model:     l.name,
		MaxTokens: int64(l.maxOutputTok),
		Messages:  wireMessages,
		System:    toAnthropicSystem(req.Instructions),
		Tools:     toAnthropicTools(req.Tools),
	}
	if req.DisableTools {
		params.ToolChoice = anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}
	}
	if req.Output != nil && req.Output.MaxOutputTokens > 0 {
		params.MaxTokens = int64(req.Output.MaxOutputTokens)
	}
	applyAnthropicOutputConfig(&params, req.Output)
	if l.deepSeek {
		if err := applyDeepSeekAnthropicThinking(&params, req.Reasoning); err != nil {
			return anthropic.MessageNewParams{}, err
		}
	} else if isMiniMaxAdaptiveThinkingModel(l.provider, l.name) {
		applyMiniMaxAdaptiveThinking(&params, req.Reasoning)
	} else if isAnthropicAdaptiveThinkingModel(l.name) {
		applyAnthropicAdaptiveThinking(&params, l.name, req.Reasoning)
	} else if thinking := anthropicThinkingConfig(l.provider, req.Reasoning); thinking != nil {
		params.Thinking = *thinking
		applyAnthropicMaxTokensForThinking(&params)
	}
	if l.promptCache {
		applyAnthropicCacheBreakpoints(&params, cachePrefixLen)
	}
	return params, nil
}

func applyDeepSeekAnthropicThinking(params *anthropic.MessageNewParams, reasoning model.ReasoningConfig) error {
	requested := strings.ToLower(strings.TrimSpace(reasoning.Effort))
	if requested == "" && reasoning.BudgetTokens <= 0 {
		return nil // DeepSeek's documented default is high.
	}
	effort := normalizeDeepSeekReasoningEffort(requested)
	switch effort {
	case "none":
		disabled := anthropic.NewThinkingConfigDisabledParam()
		params.Thinking.OfDisabled = &disabled
		return nil
	case "low", "high", "max":
	default:
		return fmt.Errorf("providers: unsupported DeepSeek Anthropic reasoning effort %q: %w", reasoning.Effort, model.ErrUnsupportedReasoningEffort)
	}
	// The Anthropic SDK requires a manual budget for enabled thinking. DeepSeek
	// ignores the budget and uses output_config.effort for actual intensity.
	thinking := anthropicThinkingConfig("deepseek", reasoning)
	if thinking == nil {
		thinking = anthropicThinkingConfig("deepseek", model.ReasoningConfig{Effort: "high"})
	}
	params.Thinking = *thinking
	applyAnthropicMaxTokensForThinking(params)
	if requested != "" {
		params.OutputConfig.Effort = anthropic.OutputConfigEffort(effort)
	}
	return nil
}

func applyAnthropicOutputConfig(params *anthropic.MessageNewParams, output *model.OutputSpec) {
	if params == nil || output == nil {
		return
	}
	var schema map[string]any
	switch output.Mode {
	case model.OutputModeJSON:
		schema = cloneAnyMap(output.JSONSchema)
		if len(schema) == 0 {
			schema = map[string]any{"type": "object"}
		}
	case model.OutputModeSchema:
		schema = cloneAnyMap(output.JSONSchema)
	}
	if len(schema) == 0 {
		return
	}
	params.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: schema}
}

func anthropicAuthOptions(cfg Config, token string) []option.RequestOption {
	auth := cfg.Auth
	if strings.TrimSpace(token) == "" {
		return nil
	}
	if key := strings.TrimSpace(auth.HeaderKey); key != "" {
		value := token
		if prefix := strings.TrimSpace(auth.Prefix); prefix != "" {
			value = prefix + " " + token
		}
		return []option.RequestOption{option.WithHeader(key, value)}
	}
	switch auth.Type {
	case model.AuthBearerToken, model.AuthOAuthToken:
		return []option.RequestOption{option.WithAuthToken(token)}
	case model.AuthNone:
		return nil
	default:
		return []option.RequestOption{option.WithAPIKey(token)}
	}
}

func isMiniMaxAdaptiveThinkingModel(provider, modelName string) bool {
	if !strings.EqualFold(strings.TrimSpace(provider), "minimax") {
		return false
	}
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	return modelName == "minimax-m3" || strings.HasPrefix(modelName, "minimax-m3-")
}

func applyMiniMaxAdaptiveThinking(params *anthropic.MessageNewParams, reasoning model.ReasoningConfig) {
	if params == nil {
		return
	}
	effort := strings.ToLower(strings.TrimSpace(reasoning.Effort))
	if effort == "none" || effort == "off" || effort == "disabled" {
		disabled := anthropic.NewThinkingConfigDisabledParam()
		params.Thinking.OfDisabled = &disabled
		return
	}
	if effort == "" && reasoning.BudgetTokens <= 0 {
		return
	}
	params.Thinking.OfAdaptive = &anthropic.ThinkingConfigAdaptiveParam{}
}

func isAnthropicAdaptiveThinkingModel(modelName string) bool {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	for _, prefix := range []string{
		"claude-fable-5",
		"claude-mythos-5",
		"claude-mythos-preview",
		"claude-opus-5",
		"claude-sonnet-5",
		"claude-haiku-5-5",
		"claude-opus-4-8",
		"claude-opus-4-7",
		"claude-opus-4-6",
		"claude-sonnet-4-6",
	} {
		if modelName == prefix || strings.HasPrefix(modelName, prefix+"-") {
			return true
		}
	}
	return false
}

func isAnthropicAlwaysOnThinkingModel(modelName string) bool {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	for _, prefix := range []string{"claude-fable-5", "claude-mythos-5", "claude-mythos-preview", "claude-opus-5-5"} {
		if modelName == prefix || strings.HasPrefix(modelName, prefix+"-") {
			return true
		}
	}
	return false
}

func isAnthropicSonnet55Model(modelName string) bool {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	return modelName == "claude-sonnet-5-5" || strings.HasPrefix(modelName, "claude-sonnet-5-5-")
}

func isAnthropicPrefixBoundThinkingModel(modelName string) bool {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	return isAnthropicSonnet55Model(modelName) || modelName == "claude-haiku-5-5" || strings.HasPrefix(modelName, "claude-haiku-5-5-")
}

func anthropicThinkingOff(effort string) bool {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "off", "disabled":
		return true
	default:
		return false
	}
}

func applyAnthropicAdaptiveThinking(params *anthropic.MessageNewParams, modelName string, reasoning model.ReasoningConfig) {
	if params == nil {
		return
	}
	adaptive := &anthropic.ThinkingConfigAdaptiveParam{}
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	sonnet55 := isAnthropicSonnet55Model(modelName)
	prefixBound := isAnthropicPrefixBoundThinkingModel(modelName)
	if prefixBound {
		// Tool discovery and refreshed instructions can change signed prefixes.
		// Let Anthropic retain valid thinking and drop only invalid blocks.
		// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking
		adaptive.SetExtraFields(map[string]any{"block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}})
	}
	if prefixBound || modelName == "claude-opus-5-5" || strings.HasPrefix(modelName, "claude-opus-5-5-") {
		// These models omit thinking text by default, including progress updates.
		adaptive.Display = anthropic.ThinkingConfigAdaptiveDisplaySummarized
		params.Thinking.OfAdaptive = adaptive
	}
	effort := strings.ToLower(strings.TrimSpace(reasoning.Effort))
	if anthropicThinkingOff(effort) {
		if sonnet55 {
			// Sonnet 5.5 rejects disabled and manual budgets. Its lowest
			// setting still returns signed thinking between tool calls.
			params.Thinking = param.Override[anthropic.ThinkingConfigParamUnion](map[string]any{"type": "between_tools"})
			return
		}
		if isAnthropicAlwaysOnThinkingModel(modelName) {
			params.Thinking.OfAdaptive = adaptive
			return
		}
		disabled := anthropic.NewThinkingConfigDisabledParam()
		params.Thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &disabled}
		return
	}
	if effort == "" && reasoning.BudgetTokens <= 0 {
		return
	}
	params.Thinking.OfAdaptive = adaptive
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		params.OutputConfig.Effort = anthropic.OutputConfigEffort(effort)
	}
}

func anthropicThinkingConfig(provider string, reasoning model.ReasoningConfig) *anthropic.ThinkingConfigParamUnion {
	budget := reasoning.BudgetTokens
	effort := strings.ToLower(strings.TrimSpace(reasoning.Effort))
	if effort == "none" || effort == "off" || effort == "disabled" {
		disabled := anthropic.NewThinkingConfigDisabledParam()
		cfg := anthropic.ThinkingConfigParamUnion{OfDisabled: &disabled}
		return &cfg
	}
	if budget <= 0 {
		switch effort {
		case "low", "minimal":
			budget = 1024
		case "medium":
			budget = 4096
		case "high":
			budget = 8192
		case "max", "maximum", "xhigh", "very_high", "very-high":
			budget = 16384
		}
	}
	if strings.EqualFold(strings.TrimSpace(provider), "minimax") && budget <= 0 {
		budget = 4096
	}
	if budget <= 0 {
		return nil
	}
	if budget < 1024 {
		budget = 1024
	}
	cfg := anthropic.ThinkingConfigParamOfEnabled(int64(budget))
	return &cfg
}

func applyAnthropicMaxTokensForThinking(params *anthropic.MessageNewParams) {
	if params == nil || params.Thinking.OfEnabled == nil {
		return
	}
	budget := params.Thinking.OfEnabled.BudgetTokens
	if budget > 0 && params.MaxTokens <= budget {
		params.MaxTokens = budget + 1
	}
}

func toAnthropicSystem(instructions []model.Part) []anthropic.TextBlockParam {
	if len(instructions) == 0 {
		return nil
	}
	out := make([]anthropic.TextBlockParam, 0, len(instructions))
	for _, part := range instructions {
		if part.Text == nil || part.Text.Text == "" {
			continue
		}
		out = append(out, anthropic.TextBlockParam{Text: part.Text.Text})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toAnthropicMessages(messages []model.Message) []anthropic.MessageParam {
	wire, _ := toAnthropicMessagesWithCachePrefix(messages, 0)
	return wire
}

func toAnthropicMessagesWithCachePrefix(messages []model.Message, tail int) ([]anthropic.MessageParam, int) {
	if len(messages) == 0 {
		return nil, 0
	}
	if tail < 0 {
		tail = 0
	}
	tailStart := len(messages) - tail
	if tailStart < 0 {
		tailStart = 0
	}
	out := make([]anthropic.MessageParam, 0, len(messages))
	var pendingToolResults []anthropic.ContentBlockParamUnion
	flushToolResults := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		out = append(out, anthropic.NewUserMessage(pendingToolResults...))
		pendingToolResults = nil
	}
	prefixLen := -1
	for i, msg := range messages {
		if i == tailStart && prefixLen < 0 {
			flushToolResults()
			prefixLen = len(out)
		}
		switch msg.Role {
		case model.RoleSystem:
			continue
		case model.RoleUser:
			flushToolResults()
			blocks := toAnthropicContentBlocks(msg.Parts, true)
			if len(blocks) > 0 {
				out = append(out, anthropic.NewUserMessage(blocks...))
			}
		case model.RoleAssistant:
			flushToolResults()
			blocks := toAnthropicContentBlocks(msg.Parts, false)
			if len(blocks) > 0 {
				out = append(out, anthropic.NewAssistantMessage(blocks...))
			}
		case model.RoleTool:
			blocks := toAnthropicToolResultBlocks(msg.Parts)
			if len(blocks) > 0 {
				pendingToolResults = append(pendingToolResults, blocks...)
			}
		}
	}
	flushToolResults()
	if len(out) == 0 {
		return nil, 0
	}
	if prefixLen < 0 {
		prefixLen = len(out)
	}
	return out, prefixLen
}

func toAnthropicContentBlocks(parts []model.Part, userRole bool) []anthropic.ContentBlockParamUnion {
	if len(parts) == 0 {
		return nil
	}
	out := make([]anthropic.ContentBlockParamUnion, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case model.PartKindText:
			if part.Text != nil {
				out = append(out, anthropic.NewTextBlock(part.Text.Text))
			}
		case model.PartKindReasoning:
			if userRole || part.Reasoning == nil {
				continue
			}
			if block, ok := anthropicReplayContentBlockFromPart(part); ok {
				out = append(out, *block)
				continue
			}
			text := ""
			if part.Reasoning.VisibleText != nil {
				text = *part.Reasoning.VisibleText
			}
			token := ""
			if part.Reasoning.Replay != nil {
				token = strings.TrimSpace(part.Reasoning.Replay.Token)
			}
			switch part.Reasoning.Visibility {
			case model.ReasoningVisibilityRedacted:
				if raw := anthropicProviderDetail(part.Reasoning.ProviderDetails, "data"); raw != "" {
					out = append(out, anthropic.NewRedactedThinkingBlock(raw))
				} else if text != "" || token != "" {
					out = append(out, anthropic.NewThinkingBlock(token, text))
				}
			default:
				if text != "" || token != "" {
					out = append(out, anthropic.NewThinkingBlock(token, text))
				}
			}
		case model.PartKindToolUse:
			if userRole || part.ToolUse == nil {
				continue
			}
			out = append(out, anthropic.NewToolUseBlock(part.ToolUse.ID, jsonRawToAny(part.ToolUse.Input), part.ToolUse.Name))
		case model.PartKindMedia:
			if !userRole || part.Media == nil || part.Media.Modality != model.MediaModalityImage {
				continue
			}
			if part.Media.Source.Kind == model.MediaSourceInline && part.Media.Source.Data != "" {
				out = append(out, anthropic.NewImageBlockBase64(part.Media.MimeType, part.Media.Source.Data))
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toAnthropicToolResultBlocks(parts []model.Part) []anthropic.ContentBlockParamUnion {
	if len(parts) == 0 {
		return nil
	}
	out := make([]anthropic.ContentBlockParamUnion, 0, len(parts))
	for _, part := range parts {
		if part.ToolResult == nil {
			continue
		}
		block := anthropic.ToolResultBlockParam{
			ToolUseID: part.ToolResult.ToolUseID,
			IsError:   anthropic.Bool(part.ToolResult.IsError),
			Content:   toAnthropicToolResultContent(part.ToolResult.Content),
		}
		out = append(out, anthropic.ContentBlockParamUnion{OfToolResult: &block})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toAnthropicToolResultContent(parts []model.Part) []anthropic.ToolResultBlockParamContentUnion {
	if len(parts) == 0 {
		return []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: "{}"}}}
	}
	out := make([]anthropic.ToolResultBlockParamContentUnion, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case model.PartKindText:
			if part.Text != nil {
				out = append(out, anthropic.ToolResultBlockParamContentUnion{
					OfText: &anthropic.TextBlockParam{Text: part.Text.Text},
				})
			}
		case model.PartKindJSON:
			if raw := part.JSONValue(); len(raw) > 0 {
				out = append(out, anthropic.ToolResultBlockParamContentUnion{
					OfText: &anthropic.TextBlockParam{Text: string(raw)},
				})
			}
		case model.PartKindMedia:
			if part.Media == nil || part.Media.Modality != model.MediaModalityImage {
				continue
			}
			if part.Media.Source.Kind != model.MediaSourceInline || part.Media.Source.Data == "" {
				continue
			}
			out = append(out, anthropic.ToolResultBlockParamContentUnion{
				OfImage: &anthropic.ImageBlockParam{
					Source: anthropic.ImageBlockParamSourceUnion{
						OfBase64: &anthropic.Base64ImageSourceParam{
							Data:      part.Media.Source.Data,
							MediaType: anthropic.Base64ImageSourceMediaType(part.Media.MimeType),
						},
					},
				},
			})
		case model.PartKindFileRef:
			if part.FileRef != nil {
				refText := strings.TrimSpace(part.FileRef.URI)
				if refText == "" {
					refText = strings.TrimSpace(part.FileRef.LocalRef)
				}
				if refText == "" {
					refText = strings.TrimSpace(part.FileRef.FileID)
				}
				if refText != "" {
					out = append(out, anthropic.ToolResultBlockParamContentUnion{
						OfText: &anthropic.TextBlockParam{Text: refText},
					})
				}
			}
		}
	}
	if len(out) == 0 {
		return []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: "{}"}}}
	}
	return out
}

func toAnthropicTools(specs []model.ToolSpec) []anthropic.ToolUnionParam {
	functionTools := model.FunctionToolDefinitions(specs)
	providerTools := anthropicProviderExecutedTools(specs)
	out := make([]anthropic.ToolUnionParam, 0, len(functionTools)+len(providerTools))
	for _, tool := range functionTools {
		schema := anthropicToolInputSchema(tool.Parameters)
		entry := anthropic.ToolUnionParamOfTool(schema, tool.Name)
		if entry.OfTool != nil {
			entry.OfTool.Description = anthropic.String(strings.TrimSpace(tool.Description))
		}
		out = append(out, entry)
	}
	out = append(out, providerTools...)
	if len(out) == 0 {
		return nil
	}
	return out
}

func anthropicToolInputSchema(schema map[string]any) anthropic.ToolInputSchemaParam {
	if len(schema) == 0 {
		return anthropic.ToolInputSchemaParam{Type: "object"}
	}
	if kind, exists := schema["type"]; !exists || kind == "" {
		normalized := make(map[string]any, len(schema)+1)
		for key, value := range schema {
			normalized[key] = value
		}
		normalized["type"] = "object"
		schema = normalized
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return anthropic.ToolInputSchemaParam{Type: "object", ExtraFields: map[string]any{}}
	}
	// ExtraFields are merged by the SDK in map iteration order. Override with
	// encoding/json's canonical map bytes to retain oneOf and stable declarations.
	return param.Override[anthropic.ToolInputSchemaParam](json.RawMessage(raw))
}

func anthropicMessageToKernel(provider string, resp *anthropic.Message) (model.Message, model.FinishReason, string, model.Usage, error) {
	if resp == nil {
		return model.Message{}, model.FinishReasonUnknown, "", model.Usage{}, fmt.Errorf("providers: anthropic response is nil")
	}
	parts := make([]model.Part, 0, len(resp.Content))
	for _, block := range resp.Content {
		switch variant := block.AsAny().(type) {
		case anthropic.TextBlock:
			parts = append(parts, model.NewTextPartWithCitations(variant.Text, anthropicTextCitations(variant.Text, variant.Citations)))
		case anthropic.ThinkingBlock:
			part := model.NewReasoningPart(variant.Thinking, model.ReasoningVisibilityVisible)
			if part.Reasoning != nil && strings.TrimSpace(variant.Signature) != "" {
				part.Reasoning.Replay = &model.ReplayMeta{
					Provider: provider,
					Kind:     anthropicReplayKindThinkingSignature,
					Token:    variant.Signature,
				}
			}
			parts = append(parts, part)
		case anthropic.RedactedThinkingBlock:
			part := model.NewReasoningPart("", model.ReasoningVisibilityRedacted)
			if part.Reasoning != nil && strings.TrimSpace(variant.Data) != "" {
				raw, _ := json.Marshal(map[string]string{"data": variant.Data})
				part.Reasoning.ProviderDetails = map[string]json.RawMessage{"anthropic": raw}
			}
			parts = append(parts, part)
		case anthropic.ToolUseBlock:
			raw := append(json.RawMessage(nil), variant.Input...)
			part := model.NewToolUsePart(variant.ID, variant.Name, raw)
			parts = append(parts, part)
		case anthropic.ServerToolUseBlock:
			if part, ok := anthropicServerToolReplayPart(provider, anthropicReplayKindServerToolUse, variant); ok {
				parts = append(parts, part)
			}
		case anthropic.WebSearchToolResultBlock:
			if part, ok := anthropicServerToolReplayPart(provider, anthropicReplayKindWebSearch, variant); ok {
				parts = append(parts, part)
			}
		}
	}
	out := model.Message{
		Role:  model.RoleAssistant,
		Parts: parts,
		Origin: &model.MessageOrigin{
			Provider:        provider,
			Model:           resp.Model,
			RawFinishReason: string(resp.StopReason),
		},
	}
	return out, normalizeAnthropicFinishReason(resp.StopReason), string(resp.StopReason), anthropicUsageToKernel(resp.Usage), nil
}

func anthropicUsageToKernel(usage anthropic.Usage) model.Usage {
	promptTokens := usage.InputTokens + usage.CacheCreationInputTokens
	cachedTokens := usage.CacheReadInputTokens
	outputTokens := usage.OutputTokens
	reasoningTokens := usage.OutputTokensDetails.ThinkingTokens
	return usageWithPresence(model.Usage{
		CacheReadAccounting:        model.CacheReadSeparate,
		PromptTokens:               int(promptTokens),
		CachedInputTokens:          int(cachedTokens),
		CacheWriteTokens:           int(usage.CacheCreationInputTokens),
		CacheWrite5mTokens:         int(usage.CacheCreation.Ephemeral5mInputTokens),
		CacheWrite1hTokens:         int(usage.CacheCreation.Ephemeral1hInputTokens),
		CachedInputTokensReported:  usage.JSON.CacheReadInputTokens.Valid(),
		CacheWriteTokensReported:   usage.JSON.CacheCreationInputTokens.Valid(),
		CacheWrite5mTokensReported: usage.CacheCreation.JSON.Ephemeral5mInputTokens.Valid(),
		CacheWrite1hTokensReported: usage.CacheCreation.JSON.Ephemeral1hInputTokens.Valid(),
		CompletionTokens:           int(outputTokens),
		ReasoningTokens:            int(reasoningTokens),
		TotalTokens:                int(promptTokens + cachedTokens + outputTokens),
	}, reportedTokenFields([]byte(usage.RawJSON())))
}

func normalizeAnthropicFinishReason(reason anthropic.StopReason) model.FinishReason {
	switch reason {
	case anthropic.StopReasonRefusal:
		return model.FinishReasonRefusal
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
		return model.FinishReasonStop
	case anthropic.StopReasonMaxTokens:
		return model.FinishReasonLength
	case anthropic.StopReasonToolUse:
		return model.FinishReasonToolCalls
	default:
		return model.FinishReasonUnknown
	}
}

func anthropicProviderDetail(details map[string]json.RawMessage, key string) string {
	if len(details) == 0 || strings.TrimSpace(key) == "" {
		return ""
	}
	raw, ok := details["anthropic"]
	if !ok || len(raw) == 0 {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	value, _ := payload[key].(string)
	return strings.TrimSpace(value)
}

func jsonRawToAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return map[string]any{}
	}
	if value == nil {
		return map[string]any{}
	}
	return value
}

// RequestTimeout reports the configured per-request budget; zero selects the SDK default.
func (l *anthropicSDKLLM) RequestTimeout() time.Duration { return l.requestTimeout }
