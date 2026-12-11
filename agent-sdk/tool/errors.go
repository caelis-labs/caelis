package tool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

// FailedReply reports a tool failure whose returned Result contains the
// diagnostic reply. Return it alongside that result to preserve its blocks.
func FailedReply(message string) error {
	if message = strings.TrimSpace(message); message == "" {
		message = "tool call failed"
	}
	return failedReplyError(message)
}

type failedReplyError string

func (e failedReplyError) Error() string { return string(e) }

// HasFailedReply reports whether err identifies an authoritative diagnostic reply.
func HasFailedReply(err error) bool {
	return FailedReplyMessage(err) != ""
}

// FailedReplyMessage returns the diagnostic from the original FailedReply,
// without including messages from wrappers around it.
func FailedReplyMessage(err error) string {
	var reply failedReplyError
	if errors.As(err, &reply) {
		return string(reply)
	}
	return ""
}

type ErrorCode = errorcode.Code

const (
	ErrorCodeNotFound           ErrorCode = "not_found"
	ErrorCodePermissionDenied   ErrorCode = "permission_denied"
	ErrorCodeSandboxDenied      ErrorCode = "sandbox_denied"
	ErrorCodeSandboxUnavailable ErrorCode = "sandbox_unavailable"
	ErrorCodeOldTextNotFound    ErrorCode = "old_text_not_found"
	ErrorCodeTooManyMatches     ErrorCode = "too_many_matches"
	// ErrorCodeUnexpectedMatchCount is retained for source compatibility.
	// Patch no longer emits it because replacement counts are no longer inputs.
	ErrorCodeUnexpectedMatchCount ErrorCode = "unexpected_match_count"
	ErrorCodeStaleRevision        ErrorCode = "stale_revision"
	ErrorCodeTimeout              ErrorCode = "timeout"
	ErrorCodeCancelled            ErrorCode = "cancelled"
	ErrorCodeOutputTruncated      ErrorCode = "output_truncated"
	ErrorCodeInvalidInput         ErrorCode = "invalid_input"
	ErrorCodeUnsupported          ErrorCode = "unsupported"
)

const (
	CommandSandboxPermissionUseDefault       = "use_default"
	CommandSandboxPermissionRequireEscalated = "require_escalated"
	CommandSandboxPermissionLegacyAdditional = "with_additional_permissions"
)

type ToolError struct {
	Code      ErrorCode
	Message   string
	Hint      string
	Retryable bool
	Err       error
}

func (e *ToolError) Error() string {
	if e == nil {
		return ""
	}
	if msg := strings.TrimSpace(e.Message); msg != "" {
		return msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Code != "" {
		return string(e.Code)
	}
	return "tool error"
}

func (e *ToolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *ToolError) ErrorCode() errorcode.Code {
	if e == nil {
		return errorcode.Unknown
	}
	return e.Code
}

func NewError(code ErrorCode, message string) *ToolError {
	return &ToolError{Code: code, Message: strings.TrimSpace(message)}
}

func WrapError(code ErrorCode, err error, message string) *ToolError {
	return &ToolError{Code: code, Message: strings.TrimSpace(firstNonEmpty(message, errorString(err))), Err: err}
}

func RejectUnknownArgs(args map[string]any, allowed ...string) error {
	if len(args) == 0 {
		return nil
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		allowedSet[key] = struct{}{}
	}
	for key := range args {
		if _, ok := allowedSet[key]; !ok {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("arg %q is not supported", key))
		}
	}
	return nil
}

func NormalizeCommandSandboxPermission(value string, allowLegacy bool) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", CommandSandboxPermissionUseDefault:
		return CommandSandboxPermissionUseDefault, nil
	case CommandSandboxPermissionRequireEscalated:
		return CommandSandboxPermissionRequireEscalated, nil
	case CommandSandboxPermissionLegacyAdditional:
		if allowLegacy {
			return CommandSandboxPermissionUseDefault, nil
		}
	}
	return "", NewError(ErrorCodeInvalidInput, fmt.Sprintf("arg %q must be %s", "sandbox_permissions", CommandSandboxPermissionAllowedValues(allowLegacy)))
}

func CommandSandboxPermissionAllowedValues(allowLegacy bool) string {
	if allowLegacy {
		return CommandSandboxPermissionUseDefault + ", " + CommandSandboxPermissionRequireEscalated + ", or " + CommandSandboxPermissionLegacyAdditional
	}
	return CommandSandboxPermissionUseDefault + " or " + CommandSandboxPermissionRequireEscalated
}

func ErrorPayload(err error) map[string]any {
	if err == nil {
		return nil
	}
	payload := map[string]any{
		"error": strings.TrimSpace(err.Error()),
	}
	var toolErr *ToolError
	if errors.As(err, &toolErr) && toolErr != nil {
		if toolErr.Code != "" {
			payload["error_code"] = string(toolErr.Code)
		}
		if hint := strings.TrimSpace(toolErr.Hint); hint != "" {
			payload["system_hint"] = hint
		}
		if toolErr.Retryable {
			payload["retryable"] = true
		}
		return payload
	}
	payload["error_code"] = string(classifyErrorCode(err))
	return payload
}

func classifyErrorCode(err error) ErrorCode {
	if code := errorcode.CodeOf(err); code != errorcode.Unknown {
		if code == errorcode.InvalidArgument {
			return ErrorCodeInvalidInput
		}
		return code
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrorCodeNotFound
	case errors.Is(err, fs.ErrPermission):
		return ErrorCodePermissionDenied
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorCodeTimeout
	default:
		return errorcode.Unknown
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
