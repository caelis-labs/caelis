package chatgptauth

import "github.com/caelis-labs/caelis/agent-sdk/errorcode"

// ErrAuthorizationDenied reports a validated OAuth denial before code exchange.
var ErrAuthorizationDenied = errorcode.New(errorcode.PermissionDenied, "ChatGPT authorization denied")

type terminalAuthenticationError struct {
	cause error
}

func (e *terminalAuthenticationError) Error() string {
	if e == nil || e.cause == nil {
		return "chatgpt oauth authentication failed"
	}
	return e.cause.Error()
}

func (e *terminalAuthenticationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *terminalAuthenticationError) Retryable() bool { return false }

func (e *terminalAuthenticationError) ErrorCode() errorcode.Code {
	return errorcode.Unauthenticated
}
