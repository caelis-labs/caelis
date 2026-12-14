// Package requestmeta tracks durable model-request provenance and prefix usage
// for runtime and chat assembly.
package requestmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type trackerKey struct{}

// Tracker is owned by the foreground attempt. Append runs after persistence and
// before control returns to chat; background jobs receive cloned snapshots only.
type Tracker struct {
	events    []*session.Event
	prefix    *session.InvocationPrefix
	prefixErr error
}

// WithTracker installs the attempt's initial canonical source.
func WithTracker(ctx context.Context, events []*session.Event, prefix *session.InvocationPrefix) (context.Context, *Tracker) {
	t := &Tracker{}
	t.Append(events...)
	// The supplied state already covers all initial events, including
	// retained inputs in an abbreviated view. Only extend it with new facts.
	t.prefix = prefix
	return context.WithValue(ctx, trackerKey{}, t), t
}

// FromContext returns the attempt tracker, or nil for standalone chat agents.
func FromContext(ctx context.Context) *Tracker {
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	return t
}

// Append records only canonical model-visible events observed by this attempt.
func (t *Tracker) Append(events ...*session.Event) {
	if t == nil {
		return
	}
	for _, event := range events {
		if session.IsMainInvocationVisibleEvent(event) {
			fact := session.CloneEvent(event)
			t.events = append(t.events, fact)
			if t.prefix != nil && t.prefixErr == nil {
				var next session.InvocationPrefix
				next, t.prefixErr = t.prefix.WithEvent(fact)
				t.prefix = &next
			}
		}
	}
}

// PrefixHash certifies the entire observed history, even when a Store
// supplies just the visible checkpoint and its uncovered tail.
func (t *Tracker) PrefixHash() (string, error) {
	if t.prefixErr != nil {
		return "", t.prefixErr
	}
	if t.prefix != nil {
		return t.prefix.Fingerprint()
	}
	return Fingerprint(t.events)
}

// Events returns an isolated source snapshot for request assembly.
func (t *Tracker) Events() []*session.Event {
	return session.CloneEvents(t.events)
}

// Fingerprint binds exact JSON content, including message origins and media.
func Fingerprint(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("runtime: fingerprint compact source: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
