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
)

const (
	defaultChatGPTBaseURL           = "https://api.openai.com/v1"
	chatGPTRequestAffinityMaxLength = 64
)

type chatGPTLLM struct {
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
	contextWindowTokens   int
	maxInputTokens        int
	imageInput            bool
	reasoningMode         string
}

func newChatGPT(cfg Config) *chatGPTLLM {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultChatGPTBaseURL
	}
	return &chatGPTLLM{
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
		contextWindowTokens:   cfg.ContextWindowTokens,
		maxInputTokens:        cfg.MaxInputTokens,
		imageInput:            cfg.ImageInput, reasoningMode: cfg.ReasoningMode,
	}
}

func (l *chatGPTLLM) Name() string {
	if l == nil {
		return ""
	}
	return l.name
}

func (l *chatGPTLLM) ProviderName() string {
	if l == nil {
		return ""
	}
	return l.provider
}

func (l *chatGPTLLM) ContextWindowTokens() int {
	if l == nil {
		return 0
	}
	return l.contextWindowTokens
}

func (l *chatGPTLLM) MaxInputTokens() int {
	if l == nil {
		return 0
	}
	return l.maxInputTokens
}

func (l *chatGPTLLM) ResetConnectionsForRetry(cause error) {
	if l != nil && l.client != nil {
		resetHTTPConnectionsForRetry(l.client, cause)
	}
}

func (l *chatGPTLLM) Generate(ctx context.Context, req *model.Request) iter.Seq2[*model.StreamEvent, error] {
	return func(yield func(*model.StreamEvent, error) bool) {
		if l == nil {
			yield(nil, fmt.Errorf("chatgpt: model is nil"))
			return
		}
		payload, err := l.buildRequest(ctx, req)
		if err != nil {
			yield(nil, err)
			return
		}
		l.stream(ctx, req, payload, nil, yield)
	}
}

func (l *chatGPTLLM) stream(ctx context.Context, req *model.Request, payload chatGPTRequest, observe func(chatGPTOutputItem), yield func(*model.StreamEvent, error) bool) {
	requestAffinity := ""
	if metadata, ok := model.ProviderRequestMetadataFromContext(ctx); ok {
		requestAffinity = chatGPTRequestAffinity(metadata.SessionAffinity)
		payload.PromptCache = requestAffinity
	}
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
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	if requestAffinity != "" {
		httpReq.Header.Set("session-id", requestAffinity)
	}
	setUserAgent(httpReq, l.userAgent)
	applyConfiguredHeaders(httpReq, l.headers)

	resp, err := doStreamingRequest(l.client, httpReq, l.responseHeaderTimeout)
	if err != nil {
		yield(nil, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		err := statusErrorWithCodes(resp, chatGPTTerminalErrorCodes)
		if errorcode.Is(err, errorcode.Unauthenticated) || errorcode.Is(err, errorcode.PermissionDenied) {
			err = &chatGPTTerminalError{cause: err}
		}
		yield(nil, err)
		return
	}

	readResponsesStream(ctx, resp.Body, req, responsesStreamConfig{
		name:                "chatgpt",
		observe:             observe,
		provider:            l.provider,
		model:               l.name,
		replayProvider:      chatGPTReplayProvider,
		contextWindowTokens: l.contextWindowTokens,
		firstEventTimeout:   l.firstEventTimeout,
		idleTimeout:         l.idleTimeout,
		terminalErrorCodes:  chatGPTTerminalErrorCodes,
	}, yield)
}

func chatGPTRequestAffinity(sessionAffinity string) string {
	key := strings.TrimSpace(sessionAffinity)
	if len(key) <= chatGPTRequestAffinityMaxLength {
		return key
	}
	// The ChatGPT backend uses session-id as request affinity and may project it
	// into the downstream prompt_cache_key. Keep the header and body on the
	// same stable value within the Responses API's 64-character limit.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

type chatGPTTerminalError struct {
	cause error
}

func (e *chatGPTTerminalError) Error() string {
	if e == nil || e.cause == nil {
		return "chatgpt: terminal authentication error"
	}
	return e.cause.Error()
}

func (e *chatGPTTerminalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *chatGPTTerminalError) Retryable() bool { return false }

func (e *chatGPTTerminalError) ErrorCode() errorcode.Code {
	if e == nil {
		return errorcode.Unknown
	}
	return errorcode.CodeOf(e.cause)
}

// RequestTimeout reports the configured per-request budget; zero selects the SDK default.
func (l *chatGPTLLM) RequestTimeout() time.Duration { return l.requestTimeout }
