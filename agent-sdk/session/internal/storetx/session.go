// Package storetx prepares common operations for the reference Session stores.
// Each backend owns its locks, durable reads and commit boundary.
package storetx

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// StartRef validates creation input and resolves the identity before locking.
// Each store retains its original fallback prefix for generated IDs.
func StartRef(req session.StartSessionRequest, generate func() string, prefix string) (session.SessionRef, error) {
	if err := session.ValidateMetadata(req.Metadata); err != nil {
		return session.SessionRef{}, err
	}
	if err := sandbox.ValidateExecutionConfig(req.ExecutionConfig); err != nil {
		return session.SessionRef{}, err
	}
	ref := session.NormalizeSessionRef(session.SessionRef{
		AppName: req.AppName, UserID: req.UserID,
		SessionID: req.PreferredSessionID, WorkspaceKey: req.Workspace.Key,
	})
	if ref.AppName == "" || ref.UserID == "" {
		return session.SessionRef{}, session.ErrInvalidSession
	}
	if ref.SessionID == "" && generate != nil {
		ref.SessionID = strings.TrimSpace(generate())
	}
	if ref.SessionID == "" {
		ref.SessionID = sdkctx.NewID(prefix)
	}
	return ref, nil
}

// MatchesRef checks a normalized lookup against the stored identity. An
// omitted qualifier does not restrict a lookup by Session ID.
func MatchesRef(active session.SessionRef, ref session.SessionRef) bool {
	return active.SessionID == ref.SessionID &&
		(ref.AppName == "" || active.AppName == ref.AppName) &&
		(ref.UserID == "" || active.UserID == ref.UserID) &&
		(ref.WorkspaceKey == "" || active.WorkspaceKey == ref.WorkspaceKey)
}

// NewSession detaches creation-bound input only after ruling out reuse.
func NewSession(ref session.SessionRef, req session.StartSessionRequest, now time.Time) session.Session {
	return session.CloneSession(session.Session{
		SessionRef: ref, CWD: req.Workspace.CWD, ExecutionConfig: req.ExecutionConfig,
		Title: req.Title, Metadata: req.Metadata, Controller: req.Controller,
		CreatedAt: now, UpdatedAt: now,
	})
}

// MutableState returns a detached, writable state even for an empty Session.
func MutableState(state map[string]any) map[string]any {
	if state == nil {
		return map[string]any{}
	}
	return session.CloneState(state)
}

// PendingApprovals snapshots requests and revision under the same lock.
// Request IDs are the index keys for both supported event encodings.
func PendingApprovals(active session.Session, pending map[string]*session.Event) []session.PendingApproval {
	var out []session.PendingApproval
	for _, id := range slices.Sorted(maps.Keys(pending)) {
		if request := pending[id]; request != nil {
			out = append(out, session.PendingApproval{
				SessionRef: active.SessionRef, Revision: active.Revision, Request: session.CloneEvent(request),
			})
		}
	}
	return out
}
