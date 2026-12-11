package codemode

import (
	"errors"
	"io/fs"
	"os"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// ErrorCodeJavaScript identifies a script exception or invalid script result.
const ErrorCodeJavaScript tool.ErrorCode = "javascript_error"

// ErrReplyTransferBudget identifies an oversized projection of a retained result.
var ErrReplyTransferBudget = NewReplyBudgetError("code mode result exceeds reply transfer budget. Full receipt retained. For a paginated read, request a smaller page.")

// ExecutionError carries a Runtime-normalized failure. Its tool result already
// contains public diagnostics and must be preserved rather than rebuilt from Err,
// whose underlying Host causes may contain private transport details.
type ExecutionError struct {
	// Message is the public script diagnostic, excluding private Host causes.
	Message string
	Code    tool.ErrorCode
	Err     error
}

func (e *ExecutionError) Error() string             { return e.Message }
func (e *ExecutionError) ErrorCode() errorcode.Code { return e.Code }
func (e *ExecutionError) Unwrap() error             { return e.Err }

// NewPublicPermissionError marks a fixed Runtime-owned permission diagnostic as
// safe for JavaScript, model and Task output. The message must not include tool
// arguments, credentials, transport details or other untrusted data.
func NewPublicPermissionError(message string) error {
	return &publicPermissionError{message: message}
}

type publicPermissionError struct {
	message string
}

func (e *publicPermissionError) Error() string { return e.message }
func (e *publicPermissionError) ErrorCode() errorcode.Code {
	return tool.ErrorCodePermissionDenied
}

// NewReplyBudgetError marks a fixed Runtime diagnostic about an already
// committed receipt whose projection exceeded a Code Mode budget.
func NewReplyBudgetError(message string) error {
	return &replyBudgetError{message: message}
}

type replyBudgetError struct{ message string }

func (e *replyBudgetError) Error() string             { return e.message }
func (e *replyBudgetError) ErrorCode() errorcode.Code { return errorcode.ResourceExhausted }

// IsRecoverableCallError reports whether an invocation can expose err as a
// script value once the Host has satisfied its admission and receipt obligations.
func IsRecoverableCallError(err error) bool {
	if err == nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		for _, child := range children {
			if !IsRecoverableCallError(child) {
				return false
			}
		}
		return len(children) != 0
	}
	switch errorcode.CodeOf(err) {
	case tool.ErrorCodeInvalidInput, errorcode.InvalidArgument, tool.ErrorCodeNotFound, tool.ErrorCodeStaleRevision,
		tool.ErrorCodeOldTextNotFound, tool.ErrorCodeTooManyMatches, tool.ErrorCodeUnexpectedMatchCount, errorcode.ResourceExhausted:
		return true
	case errorcode.Unknown:
		return tool.HasFailedReply(err) || errors.Is(err, fs.ErrNotExist)
	default:
		// Typed transport, authority and uncertain-effect errors take precedence
		// over a diagnostic body attached by the tool.
		return false
	}
}

// PublicHostError projects a Host failure for JavaScript, model and Task output.
// Only typed input details, explicitly safe permission diagnostics and fixed
// recovery guidance cross this boundary; transport bodies, credentials and
// arbitrary internal error chains stay private.
func PublicHostError(name string, err error) *tool.ToolError {
	code := errorcode.CodeOf(err)
	if payload := tool.ErrorPayload(err); payload != nil {
		if value, ok := payload["error_code"].(string); ok {
			code = errorcode.Code(value)
		}
	}
	if len(name) > 192 {
		name = name[:192]
	}
	label := string(code)
	if len(label) > 64 {
		label = "unknown"
		code = errorcode.Unknown
	}
	message := "[" + label + "]"
	if name != "" {
		message = name + " " + message
	}
	switch code {
	case tool.ErrorCodeStaleRevision:
		return tool.NewError(code, message+": tool schema changed; use tools.search again and revise arguments before calling.")
	case errorcode.ResourceExhausted:
		var detail *replyBudgetError
		if errors.As(err, &detail) && len(detail.message) <= 192 {
			return tool.NewError(code, message+": "+detail.message)
		}
		return tool.NewError(code, message+": Host resource limit reached")
	case errorcode.UnknownOutcome:
		return tool.NewError(code, message+": tool outcome is unknown; do not replay the effect.")
	}
	var pathError *os.PathError
	if code == tool.ErrorCodeNotFound && errors.Is(err, fs.ErrNotExist) && errors.As(err, &pathError) {
		path := pathError.Path
		if len(path) > 512 {
			path = path[:512]
		}
		return tool.NewError(code, message+": $.path: file does not exist: "+path)
	}
	var permission *publicPermissionError
	if code == tool.ErrorCodePermissionDenied && errors.As(err, &permission) {
		detail := permission.message
		if len(detail) > 768 {
			detail = detail[:768]
		}
		return tool.NewError(code, message+": "+detail)
	}
	var validation *tool.ToolError
	if (code == tool.ErrorCodeInvalidInput || code == errorcode.InvalidArgument) && errors.As(err, &validation) && validation.Err == nil {
		detail := validation.Message
		if len(detail) > 768 {
			detail = detail[:768]
		}
		return tool.NewError(code, message+": "+detail)
	}
	if code == tool.ErrorCodeNotFound {
		return tool.NewError(code, message+": tool or requested resource was not found")
	}
	return tool.NewError(code, message+": Host request failed")
}
