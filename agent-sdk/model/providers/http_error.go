package providers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
)

// contextOverflowKeywords are vendor-agnostic patterns that indicate a context
// window overflow in HTTP error responses. Individual providers may also
// detect overflow in their own response parsing.
var contextOverflowKeywords = []string{
	"context length",
	"context window",
	"prompt is too long",
	"too many tokens",
	"maximum context",
	"input is too long",
	"token limit",
	"max context",
}

func statusError(resp *http.Response) error {
	return statusErrorWithCodes(resp, nil)
}

func statusErrorWithCodes(resp *http.Response, codes map[string]responsesErrorClassification) error {
	if resp == nil {
		return errorcode.New(errorcode.Internal, "model: empty http response")
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	body := strings.TrimSpace(string(raw))
	diagnostic := strings.TrimSpace(string(raw[:min(len(raw), 4096)]))
	message := ""
	if body == "" {
		message = fmt.Sprintf("model: http status %d", resp.StatusCode)
	} else {
		message = fmt.Sprintf("model: http status %d body=%s", resp.StatusCode, diagnostic)
	}
	base := newProviderHTTPError(resp.StatusCode, body, resp.Header, errorcode.New(httpErrorCode(resp.StatusCode), message), codes)
	return classifyProviderRequestError(base, body, resp.StatusCode, true)
}

// In-band errors can arrive after provider tools start. Only expose a
// recoverable overflow when repeating generation is safe for that request.
func classifyProviderRequestError(err error, detail string, status int, allowOverflowRecovery bool) error {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if looksLikeImageInputError(detail) {
			return &imageInputError{cause: err}
		}
	}
	if allowOverflowRecovery && looksLikeContextOverflow(detail, status) {
		return &model.ContextOverflowError{Cause: err}
	}
	return err
}

func httpErrorCode(status int) errorcode.Code {
	code := errorcode.InvalidArgument
	switch {
	case status == http.StatusUnauthorized:
		code = errorcode.Unauthenticated
	case status == http.StatusForbidden:
		code = errorcode.PermissionDenied
	case status == http.StatusNotFound:
		code = errorcode.NotFound
	case status == http.StatusRequestTimeout:
		code = errorcode.Timeout
	case status == http.StatusPaymentRequired:
		code = errorcode.FailedPrecondition
	case status == http.StatusTooManyRequests:
		code = errorcode.RateLimited
	case status == 529:
		code = errorcode.Overloaded
	case status >= 500 && status != http.StatusNotImplemented && status != http.StatusHTTPVersionNotSupported:
		code = errorcode.Unavailable
	}
	return code
}

type providerHTTPError struct {
	cause             error
	code              errorcode.Code
	after             time.Duration
	unsupportedEffort bool
}

func (e *providerHTTPError) Is(target error) bool {
	return target == model.ErrUnsupportedReasoningEffort && e.unsupportedEffort
}

func (e *providerHTTPError) Error() string             { return e.cause.Error() }
func (e *providerHTTPError) Unwrap() error             { return e.cause }
func (e *providerHTTPError) ErrorCode() errorcode.Code { return e.code }
func (e *providerHTTPError) RetryAfter() time.Duration { return e.after }
func (e *providerHTTPError) Retryable() bool {
	return e.code == errorcode.Unavailable || e.code == errorcode.Timeout || e.code == errorcode.RateLimited || e.code == errorcode.Overloaded
}

func newProviderHTTPError(status int, body string, header http.Header, cause error, codes map[string]responsesErrorClassification) error {
	code := httpErrorCode(status)
	after := retryAfter(header, time.Now())
	// Code is a string in compatible APIs and a number in Google's native
	// errors. Decode it independently so numeric codes cannot discard details.
	var payload struct {
		Error struct {
			providerErrorPayload
			Param json.RawMessage `json:"param"`
		} `json:"error"`
	}
	var unsupportedEffort bool
	if json.Unmarshal([]byte(body), &payload) == nil {
		var specific string
		_ = json.Unmarshal(payload.Error.Code, &specific)
		specific = strings.ToLower(strings.TrimSpace(specific))
		if (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) &&
			isEffortRejection(specific, payload.Error.Param) {
			unsupportedEffort = true
		}
		terminal, delay := googleErrorDetails(payload.Error.Details)
		after = max(after, delay)
		if status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusPaymentRequired {
			if class, ok := codes[specific]; ok {
				code = class.errorCode
			} else if class, ok := responsesTerminalErrorCodes[specific]; ok {
				code = class.errorCode
			} else if terminal != "" {
				code = terminal
			} else if class, ok := responsesTransientErrorCodes[specific]; ok {
				code = class.errorCode
			} else if native, ok := googleStatusCode(payload.Error.Status); ok {
				code = native
			} else if class, ok := responsesTerminalErrorTypes[strings.ToLower(payload.Error.Type)]; ok {
				code = class.errorCode
			} else {
				switch strings.ToLower(payload.Error.Type) {
				case "overloaded_error":
					code = errorcode.Overloaded
				case "rate_limit_error":
					code = errorcode.RateLimited
				case "api_error":
					code = errorcode.Unavailable
				case "timeout_error":
					code = errorcode.Timeout
				}
			}
		}
	}
	return &providerHTTPError{cause: cause, code: code, after: after, unsupportedEffort: unsupportedEffort && code == errorcode.InvalidArgument}
}

// A generic 400 or a diagnostic mentioning reasoning is insufficient.
func isEffortRejection(code string, raw json.RawMessage) bool {
	if code != "unsupported_value" && code != "unsupported_parameter" {
		return false
	}
	var param string
	return json.Unmarshal(raw, &param) == nil && (param == "reasoning.effort" || param == "reasoning_effort")
}

func retryAfter(header http.Header, now time.Time) time.Duration {
	var delay time.Duration
	if millis, err := strconv.ParseInt(header.Get("Retry-After-Ms"), 10, 64); err == nil && millis > 0 && millis <= int64((1<<63-1)/time.Millisecond) {
		delay = time.Duration(millis) * time.Millisecond
	}
	value := header.Get("Retry-After")
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 && seconds <= int64((1<<63-1)/time.Second) {
		return max(delay, time.Duration(seconds)*time.Second)
	}
	if date, err := http.ParseTime(value); err == nil {
		delay = max(delay, date.Sub(now))
	}
	return delay
}

// An invalid image cannot become valid by replaying the same request. Keep
// the original provider diagnostic and code while excluding this specific
// failure from the otherwise broad compatible-gateway retry policy.
type imageInputError struct{ cause error }

func (e *imageInputError) Error() string           { return e.cause.Error() }
func (e *imageInputError) Unwrap() error           { return e.cause }
func (*imageInputError) Retryable() bool           { return false }
func (*imageInputError) ErrorCode() errorcode.Code { return errorcode.InvalidArgument }

// HTTP bodies and Responses SSE envelopes use the same permanent image codes
// and messages, including gateways that supply only an underscore-delimited code.
func looksLikeImageInputError(detail string) bool {
	lower := strings.ReplaceAll(strings.ToLower(detail), "_", " ")
	for _, phrase := range []string{
		"unsupported image", "invalid image", "image parse error", "image too small",
		"could not decode image", "unable to decode image", "image could not be decoded",
		"image exceeds", "image too large", "image file too large", "image dimensions exceed", "image size exceeds",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func looksLikeContextOverflow(body string, statusCode int) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusRequestEntityTooLarge && statusCode != http.StatusFailedDependency {
		return false
	}
	if strings.TrimSpace(body) == "" {
		return false
	}
	lower := strings.ReplaceAll(strings.ToLower(body), "_", " ")
	// Gemini reports the measured input and maximum as separate counts.
	if strings.Contains(lower, "input token count") && strings.Contains(lower, "exceeds the maximum number of tokens") {
		return true
	}
	for _, kw := range contextOverflowKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}
