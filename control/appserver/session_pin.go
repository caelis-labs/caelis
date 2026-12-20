package appserver

import (
	"context"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

// CapabilitySessionPins permits principal-scoped, idempotent Session pin updates.
const CapabilitySessionPins = "session-pins-v1"

// SessionPinClient changes a single pin for the authenticated principal.
type SessionPinClient interface {
	SetSessionPinned(context.Context, string, bool) error
}

// SessionPinService is the optional write side of the Session workbench.
type SessionPinService interface {
	SessionWorkbenchService
	SetSessionPinned(context.Context, Principal, string, bool) error
}

func (c *boundSessionClient) SetSessionPinned(ctx context.Context, id string, pinned bool) error {
	service, ok := c.service.(SessionPinService)
	if !ok {
		return errorcode.New(errorcode.Unsupported, "Session pins unavailable")
	}
	return service.SetSessionPinned(ctx, c.boundPrincipal(), id, pinned)
}

// SetSessionPinned uses exactly the workbench directory's scope, including
// exclusions for managed Sessions. Pins never mutate a Session or its activity.
func (c *Client) SetSessionPinned(ctx context.Context, principal Principal, id string, pinned bool) error {
	if !c.HasSessionWorkbench() {
		return errorcode.New(errorcode.Unsupported, "Session pins unavailable")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errorcode.New(errorcode.InvalidArgument, "Session ID is required")
	}
	visible, err := c.listSessionDirectory(ctx, principal, session.ListSessionsRequest{IncludeIDs: []string{id}, Limit: 1})
	if err != nil {
		return err
	}
	if len(visible.Sessions) != 1 || visible.Sessions[0].SessionID != id {
		return ErrUnauthorized
	}
	return c.config.SessionWorkbench.setPinned(ctx, principal.ID, id, pinned)
}

func (s *SessionWorkbenchStore) setPinned(ctx context.Context, principal, id string, pinned bool) error {
	query := "DELETE FROM session_workbench_pins WHERE principal_id = ? AND session_id = ?"
	if pinned {
		query = `INSERT INTO session_workbench_pins (principal_id, session_id) VALUES (?, ?)
ON CONFLICT(principal_id, session_id) DO NOTHING`
	}
	_, err := s.db.ExecContext(ctx, query, principal, id)
	return err
}
