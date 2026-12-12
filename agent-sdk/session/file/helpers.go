package file

import (
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sdkctx"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

func (s *Store) nextID(prefix string, custom func() string) string {
	if custom != nil {
		if id := strings.TrimSpace(custom()); id != "" {
			return id
		}
	}
	if strings.TrimSpace(prefix) == "session" {
		return sdkctx.NewID("s")
	}
	return sdkctx.NewID(prefix)
}

func (s *Store) now() time.Time {
	return s.clock()
}

func matchesRef(sess session.Session, ref session.SessionRef) bool {
	ref = session.NormalizeSessionRef(ref)
	if ref.SessionID != "" && sess.SessionID != ref.SessionID {
		return false
	}
	if ref.AppName != "" && sess.AppName != ref.AppName {
		return false
	}
	if ref.UserID != "" && sess.UserID != ref.UserID {
		return false
	}
	if ref.WorkspaceKey != "" && sess.WorkspaceKey != ref.WorkspaceKey {
		return false
	}
	return true
}

func sanitizeSessionID(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "session"
	}
	var b strings.Builder
	for _, r := range sessionID {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func workspaceDirName(workspaceKey string) string {
	workspaceKey = strings.TrimSpace(workspaceKey)
	if workspaceKey == "" {
		return "workspace"
	}
	return sanitizeSessionID(workspaceKey)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func persistedEvents(events []*session.Event) []*session.Event {
	out := make([]*session.Event, 0, len(events))
	for _, event := range events {
		if event == nil || session.IsTransient(event) {
			continue
		}
		out = append(out, session.CloneEvent(event))
	}
	return out
}

func cloneState(in map[string]any) map[string]any {
	out := session.CloneState(in)
	if out == nil {
		return map[string]any{}
	}
	return out
}
