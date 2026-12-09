package gatewayapp

import (
	"context"
	"errors"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// applicationSourceContextKey carries Control-admitted provenance only between
// application prompt dispatch and the native Turn resolver. It is not metadata
// supplied by a model, tool, or serialized request body.
type applicationSourceContextKey struct{}

func (b *controlCommandBackend) admitProfilePrompt(ctx context.Context, principal appserver.Principal, req appserver.PromptRequest) (context.Context, appserver.PromptRequest, error) {
	store := b.composition.authorities.sessionProfiles
	scope, err := appserver.SessionScope(principal)
	if err != nil {
		return ctx, appserver.PromptRequest{}, err
	}
	if err := store.CheckActive(ctx, scope); err != nil {
		return ctx, appserver.PromptRequest{}, err
	}
	binding, err := store.GetBinding(ctx, scope, req.SessionID)
	if err != nil {
		return ctx, appserver.PromptRequest{}, err
	}
	if binding.Archived {
		return ctx, appserver.PromptRequest{}, appserver.ErrSessionClosed
	}
	source := sessionprofile.Source{Kind: strings.TrimSpace(req.SourceKind), OperationID: req.OperationID}
	if source.Kind == "authorized_background" {
		grantSession := req.SessionID
		if binding.Child != nil {
			grantSession = binding.Child.RootSessionID
		}
		source, err = store.AdmitBackgroundSource(ctx, scope, grantSession, req.GrantID, req.OperationID)
		if err != nil {
			return ctx, appserver.PromptRequest{}, err
		}
	}
	if binding.Child != nil {
		// A child channel inherits the parent's source; it cannot relabel
		// background work or non-authorizing evidence as a new user request.
		original := binding.Child.Source
		if source.Kind != original.Kind || source.GrantID != original.GrantID || source.AuthorizedSource != original.AuthorizedSource {
			return ctx, appserver.PromptRequest{}, appserver.ErrUnauthorized
		}
		source = original
	}
	if err := sessionprofile.ValidateSource(source); err != nil {
		return ctx, appserver.PromptRequest{}, errorcode.Wrap(errorcode.InvalidArgument, "gatewayapp: invalid application prompt source", err)
	}
	// The concrete application source is not caller-selected SDK metadata. It
	// remains bound to this accepted operation throughout model tool dispatch.
	return context.WithValue(ctx, applicationSourceContextKey{}, source), req, nil
}

// recoverProfileCreation observes immutable assembly evidence and canonical
// Session identity. It never creates a Session, repairs a binding, or activates
// execution, and never substitutes the Session's mutable latest revision.
func (b *controlCommandBackend) recoverProfileCreation(ctx context.Context, p appserver.Principal, intent appserver.OperationIntent) (appserver.CommandResult, bool, error) {
	if b == nil || b.composition == nil || b.composition.authorities.sessionProfiles == nil {
		return appserver.CommandResult{}, false, nil
	}
	scope, err := appserver.SessionScope(p)
	if err != nil {
		return appserver.CommandResult{}, false, err
	}
	id := sessionprofile.SessionID(scope, intent.OperationID)
	binding, err := b.composition.authorities.sessionProfiles.GetBinding(ctx, scope, id)
	if errors.Is(err, sessionprofile.ErrNotFound) {
		return appserver.CommandResult{}, false, nil
	}
	if err != nil {
		return appserver.CommandResult{}, false, err
	}
	if binding.Child != nil || binding.CreationDigest != intent.Digest || binding.CreationRevision == nil {
		return appserver.CommandResult{}, false, nil
	}
	active, err := b.composition.sessions.Session(ctx, session.SessionRef{SessionID: id})
	if errors.Is(err, session.ErrSessionNotFound) {
		return appserver.CommandResult{}, false, nil
	}
	if err != nil {
		return appserver.CommandResult{}, false, err
	}
	if active.UserID != p.ID || active.Metadata[sessionprofile.CreationDigestMetadataKey] != intent.Digest || active.Revision < *binding.CreationRevision {
		return appserver.CommandResult{}, false, appserver.ErrOperationConflict
	}
	return appserver.CommandResult{OperationID: intent.OperationID, SessionID: id, Outcome: appserver.OutcomeCommitted, Revision: *binding.CreationRevision}, true, nil
}
