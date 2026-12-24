package chatgptauth

import (
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

const expiredMessage = "Authentication expired. Please sign in again."

var (
	// ErrNoCredentials indicates a missing or signed-out registration.
	ErrNoCredentials = errorcode.New(errorcode.Unauthenticated, expiredMessage)
	// ErrReauthenticationRequired indicates a grant that cannot be renewed.
	ErrReauthenticationRequired = errorcode.New(errorcode.Unauthenticated, expiredMessage)
)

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

// ErrPreparation identifies a failed attempt before any token exchange.
var ErrPreparation = errors.New("ChatGPT sign-in preparation failed")

// Only a positively malformed active record is eligible for removal.
var errMalformed = errorcode.New(errorcode.Unauthenticated, expiredMessage)

// ErrVersion protects records from unsupported credential schemas.
var ErrVersion = errors.New("unsupported ChatGPT credential version")

// ErrStorage identifies inaccessible local credential storage.
var ErrStorage = errors.New("ChatGPT credential storage unavailable")

// ErrListener identifies loopback listener setup failure.
var ErrListener = errors.New("ChatGPT callback listener unavailable")

// exchangeState is scoped to one synchronous authentication attempt, including
// silent refresh before browser sign-in.
type exchangeState struct{ started bool }
type exchangeKey struct{}
