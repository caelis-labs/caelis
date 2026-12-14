package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
)

// InvocationSessionReader optionally reads only main model source. It may
// omit events covered by the current checkpoint, except retained inputs.
// The Prefix must cover every main invocation event, including omitted
// ones, whenever the returned source is incomplete.
type InvocationSessionReader interface {
	LoadInvocationSession(context.Context, SessionRef) (InvocationWindow, error)
}

// InvocationWindow contains the checkpoint-relative model source at one
// committed revision. A nil Prefix means Events is the entire main source.
// Replay, context editing and checkpoint adoption use the original history.
type InvocationWindow struct {
	LoadedSession
	Prefix *InvocationPrefix
}

// InvocationPrefix is an immutable SHA-256 state over the unclosed JSON
// array of canonical main events. Its zero value precedes the first event.
// The resulting digest is identical to hashing the entire source for the
// existing model sampling contract. It is never persisted as authority.
type InvocationPrefix struct{ open hash.Cloner }

// WithEvent adds the next main invocation event without mutating earlier
// snapshots held by the Store or the running attempt.
func (p InvocationPrefix) WithEvent(e *Event) (InvocationPrefix, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return InvocationPrefix{}, err
	}
	var next hash.Cloner
	if p.open == nil {
		var ok bool
		next, ok = sha256.New().(hash.Cloner)
		if !ok {
			return InvocationPrefix{}, errors.ErrUnsupported
		}
		next.Write([]byte("["))
	} else {
		next, err = p.open.Clone()
		if err != nil {
			return InvocationPrefix{}, err
		}
		next.Write([]byte(","))
	}
	next.Write(data)
	return InvocationPrefix{open: next}, nil
}

// Fingerprint closes a copy and returns the full sampled prefix hash.
func (p InvocationPrefix) Fingerprint() (string, error) {
	if p.open == nil {
		return "", ErrInvalidEvent
	}
	h, err := p.open.Clone()
	if err != nil {
		return "", err
	}
	h.Write([]byte("]"))
	return hex.EncodeToString(h.Sum(nil)), nil
}
