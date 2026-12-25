package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/google/uuid"
)

const (
	defaultXAIResponsesBaseURL           = "https://cli-chat-proxy.grok.com/v1"
	xAIResponsesRequestAffinityMaxLength = 64
)

// xAI Responses has not been verified to accept strict function-tool
// declarations. Keep this independent from the ChatGPT OAuth strategy even
// though both dialects currently share the flattened wire shape.
const xAIResponsesStrictFunctionTools = false

// xAIResponsesLLM implements xAI's Responses dialect without inheriting the
// ChatGPT-only headers, endpoint, or request-affinity semantics.
type xAIResponsesLLM struct {
	name                  string
	provider              string
	baseURL               string
	headers               map[string]string
	userAgent             string
	client                *http.Client
	requestTimeout        time.Duration
	responseHeaderTimeout time.Duration
	firstEventTimeout     time.Duration
	idleTimeout           time.Duration
	maxOutputTok          int
	contextWindowTokens   int
	maxInputTokens        int
	imageInput            bool
}

func newXAIResponses(cfg Config) *xAIResponsesLLM {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultXAIResponsesBaseURL
	}
	return &xAIResponsesLLM{
		name:                  strings.TrimSpace(cfg.Model),
		provider:              strings.TrimSpace(cfg.Provider),
		baseURL:               baseURL,
		headers:               cloneHeaders(cfg.Headers),
		userAgent:             cfg.UserAgent,
		client:                coalesceHTTPClient(cfg.HTTPClient),
		requestTimeout:        cfg.Timeout,
		responseHeaderTimeout: normalizeStreamResponseHeaderTimeout(cfg.StreamResponseHeaderTimeout),
		firstEventTimeout:     normalizeStreamFirstEventTimeout(cfg.StreamFirstEventTimeout),
		idleTimeout:           normalizeStreamIdleTimeout(cfg.StreamIdleTimeout),
		maxOutputTok:          cfg.MaxOutputTok,
		contextWindowTokens:   cfg.ContextWindowTokens,
		maxInputTokens:        cfg.MaxInputTokens,
		imageInput:            cfg.ImageInput,
	}
}

func (l *xAIResponsesLLM) Name() string {
	if l == nil {
		return ""
	}
	return l.name
}

func (l *xAIResponsesLLM) ProviderName() string {
	if l == nil {
		return ""
	}
	return l.provider
}

func (l *xAIResponsesLLM) ContextWindowTokens() int {
	if l == nil {
		return 0
	}
	return l.contextWindowTokens
}

func (l *xAIResponsesLLM) MaxInputTokens() int {
	if l == nil {
		return 0
	}
	return l.maxInputTokens
}

func (l *xAIResponsesLLM) ResetConnectionsForRetry(cause error) {
	if l != nil && l.client != nil {
		resetHTTPConnectionsForRetry(l.client, cause)
	}
}

func (l *xAIResponsesLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if l == nil {
			yield(nil, fmt.Errorf("xai responses: model is nil"))
			return
		}
		payload, err := xAIResponsesRequestFromModel(req, l.name, l.maxOutputTok)
		if err != nil {
			yield(nil, err)
			return
		}
		affinity := xAIResponsesSessionAffinity(ctx)
		payload.PromptCache = affinity
		raw, err := json.Marshal(payload)
		if err != nil {
			yield(nil, err)
			return
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, l.baseURL+"/responses", bytes.NewReader(raw))
		if err != nil {
			yield(nil, err)
			return
		}
		applyConfiguredHeaders(httpReq, l.headers)
		applyXAIResponsesHeaders(httpReq, "text/event-stream", l.name, l.userAgent, xAIResponsesWireIdentity{
			conversationID: affinity,
			requestID:      uuid.NewString(),
			sessionID:      affinity,
		})

		resp, err := doStreamingRequest(l.client, httpReq, l.responseHeaderTimeout)
		if err != nil {
			yield(nil, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusMultipleChoices {
			err := statusError(resp)
			if errorcode.Is(err, errorcode.Unauthenticated) || errorcode.Is(err, errorcode.PermissionDenied) {
				err = &xAIResponsesTerminalError{cause: err}
			}
			yield(nil, err)
			return
		}

		readResponsesStream(ctx, resp.Body, req, responsesStreamConfig{
			name:                "xai responses",
			provider:            l.provider,
			model:               l.name,
			replayProvider:      "xai",
			contextWindowTokens: l.contextWindowTokens,
			firstEventTimeout:   l.firstEventTimeout,
			idleTimeout:         l.idleTimeout,
		}, yield)
	}
}

type xAIResponsesWireIdentity struct {
	conversationID string
	requestID      string
	sessionID      string
}

func xAIResponsesSessionAffinity(ctx context.Context) string {
	if metadata, ok := model.ProviderRequestMetadataFromContext(ctx); ok {
		return xAIResponsesRequestAffinity(metadata.SessionAffinity)
	}
	return uuid.NewString()
}

func xAIResponsesRequestAffinity(sessionAffinity string) string {
	key := strings.TrimSpace(sessionAffinity)
	if len(key) <= xAIResponsesRequestAffinityMaxLength {
		return key
	}
	// Keep Grok's conversation, session, and prompt-cache routing on one stable
	// value within the Responses API's 64-character cache-key limit.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func applyXAIResponsesHeaders(req *http.Request, accept, modelName, userAgent string, identity xAIResponsesWireIdentity) {
	if req == nil {
		return
	}
	for name := range req.Header {
		if xAIResponsesReservedHeader(name) {
			req.Header.Del(name)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	setUserAgent(req, userAgent)
	req.Header.Set("x-grok-model-override", strings.TrimSpace(modelName))
	req.Header.Set("x-grok-conv-id", identity.conversationID)
	req.Header.Set("x-grok-req-id", identity.requestID)
	req.Header.Set("x-grok-session-id", identity.sessionID)
}

func xAIResponsesReservedHeader(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(name, "x-grok-") {
		return true
	}
	switch name {
	case "accept", "authorization", "content-type", "session-id", "session_id", "user-agent",
		"x-authenticateresponse", "x-client-request-id", "x-session-id", "x-userid", "x-xai-token-auth":
		return true
	default:
		return false
	}
}

func xAIResponsesRequestFromModel(req *model.Request, modelName string, maxOutputTok int) (chatGPTRequest, error) {
	if req == nil {
		return chatGPTRequest{}, fmt.Errorf("model: request is nil")
	}
	if req.Reasoning.BudgetTokens > 0 {
		return chatGPTRequest{}, errorcode.New(errorcode.Unsupported, "xai responses: reasoning token budgets are unsupported")
	}
	if req.Output != nil && req.Output.Mode != "" && req.Output.Mode != model.OutputModeText {
		return chatGPTRequest{}, &model.OutputSpecError{
			Mode:   req.Output.Mode,
			Detail: "xAI Responses structured output is not implemented",
		}
	}
	if req.Output != nil && req.Output.MaxOutputTokens > 0 {
		maxOutputTok = req.Output.MaxOutputTokens
	}
	instructions, input, err := openAIResponsesInputs(req.Instructions, req.Messages, "xai")
	if err != nil {
		return chatGPTRequest{}, err
	}
	tools := chatGPTTools(req.Tools, xAIResponsesStrictFunctionTools)
	toolChoice := ""
	if len(tools) > 0 {
		toolChoice = "auto"
	}
	if req.DisableTools {
		toolChoice = "none"
	}
	effort := strings.TrimSpace(req.Reasoning.Effort)
	var include []string
	var reasoning *chatGPTReasoning
	if effort != "" {
		include = []string{"reasoning.encrypted_content"}
		reasoning = &chatGPTReasoning{Effort: effort, Summary: "concise"}
	}
	return chatGPTRequest{
		Model:        strings.TrimSpace(modelName),
		Input:        input,
		Instructions: instructions,
		Tools:        tools,
		ToolChoice:   toolChoice,
		MaxOutputTok: maxOutputTok,
		Store:        false,
		Include:      include,
		Reasoning:    reasoning,
		Stream:       true,
	}, nil
}

type xAIResponsesTerminalError struct {
	cause error
}

func (e *xAIResponsesTerminalError) Error() string {
	if e == nil || e.cause == nil {
		return "xai responses: terminal authentication error"
	}
	return e.cause.Error()
}

func (e *xAIResponsesTerminalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *xAIResponsesTerminalError) Retryable() bool { return false }

func (e *xAIResponsesTerminalError) ErrorCode() errorcode.Code {
	if e == nil {
		return errorcode.Unknown
	}
	return errorcode.CodeOf(e.cause)
}

// RequestTimeout reports the configured per-request budget; zero selects the SDK default.
func (l *xAIResponsesLLM) RequestTimeout() time.Duration { return l.requestTimeout }
