package gatewayapp

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/sessionprofile"

	appserver "github.com/caelis-labs/caelis/control/appserver"
	controltaskstream "github.com/caelis-labs/caelis/control/taskstream"
)

// taskStreamAuthorizer adapts command-client Session ownership policy to the
// independent Task observation contract. The explicit principal mapping keeps
// taskstream free of command request vocabulary.
type taskStreamAuthorizer struct {
	inner appserver.SessionAuthorizer
}

func (a taskStreamAuthorizer) AuthorizeTaskStream(ctx context.Context, principal controltaskstream.Principal, sessionID string) error {
	return a.inner.Authorize(ctx, appserver.Principal{
		ID: principal.ID, Roles: append([]string(nil), principal.Roles...),
	}, appserver.ActionSessionInspect, sessionID)
}

var _ controltaskstream.Authorizer = taskStreamAuthorizer{}

// AuthorizeChildHistory checks the immutable creation relation as well as the
// parent Session permission already checked by AuthorizeTaskStream.
func (a taskStreamAuthorizer) AuthorizeChildHistory(ctx context.Context, parent, child session.Session, taskID string) error {
	profiles := a.inner.SessionProfiles
	owner, err := profiles.BindingForActiveSession(ctx, parent)
	if err != nil && !errors.Is(err, sessionprofile.ErrNotFound) {
		return err
	}
	bound, childErr := profiles.BindingForActiveSession(ctx, child)
	if errors.Is(err, sessionprofile.ErrNotFound) && errors.Is(childErr, sessionprofile.ErrNotFound) {
		return nil
	}
	if err != nil || childErr != nil || bound.Scope != owner.Scope || bound.Child == nil || bound.Child.ParentSessionID != parent.SessionID || bound.Child.ParentTaskID != taskID {
		return appserver.ErrUnauthorized
	}
	return nil
}
